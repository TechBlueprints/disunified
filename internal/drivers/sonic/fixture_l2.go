package sonic

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// The FixtureRunner's model of disunified-l2d's installation (l2.go): the
// capture's l2d section is the switch's state, and each write updates it the
// way the switch would, so the next Collect reads it back.

var installRe = regexp.MustCompile(`^t=\$\(mktemp\) && echo (\S+) \| base64 -d > "\$t" && sudo install -D -m (\d+) "\$t" (\S+)\.new && sudo sync \S+ && sudo mv -f \S+ \S+ && rm -f "\$t" \|\| \{ rm -f "\$t"; exit 1; \}$`)

// confTakenRe is confTakenWait's line.
var confTakenRe = regexp.MustCompile(`^for i in \$\(seq 50\); do \[ "\$\(cat ` + regexp.QuoteMeta(l2dConfTaken) + ` 2>/dev/null\)" = ([0-9a-f]{64}) \] && break; sleep 0\.1; done$`)

func (f *FixtureRunner) l2Inst() l2Inst {
	in := parseL2Inst(f.section("l2d"))
	if in.Files == nil {
		in.Files = map[string]string{}
	}
	return in
}

// CurrentL2d makes the capture's installed disunified-l2d files the ones
// this build ships (l2d.py, the bridge-stp hook, the units, the reboot
// pre-check where it is ours or absent), as on a switch
// that runs this build. A replay of the controller's pushes uses it: a
// capture taken under an older l2d.py would otherwise ask every reconcile to
// install the new one, which is no fault of the pushes.
func (f *FixtureRunner) CurrentL2d() {
	f.mu.Lock()
	defer f.mu.Unlock()
	in := f.l2Inst()
	if !in.present {
		return
	}
	for path, body := range map[string]string{l2dPath: l2dScript, bridgeSTP: bridgeSTPScript, l2dUnitPath: l2dUnit, leaveUnitPath: leaveUnit} {
		if in.Files[path] != "" {
			in.Files[path] = sha(body)
		}
	}
	// the leave unit (§11.47) came with l2d's build: a capture from before
	// it has l2d alone, and this build would have installed the unit with it
	if in.Files[l2dPath] != "" && in.Files[leaveUnitPath] == "" {
		in.Files[leaveUnitPath] = sha(leaveUnit)
	}
	if in.Leave != nil && in.Leave.PreCheck != "" && (in.Leave.PreCheckSHA == "" || in.Leave.PreCheckOurs) {
		in.Leave.PreCheckSHA, in.Leave.PreCheckOurs = sha(leavePreCheckScript), true
	}
	f.setL2Inst(in)
}

func (f *FixtureRunner) setL2Inst(in l2Inst) {
	b, _ := json.Marshal(in)
	f.setSection("l2d", string(b)+"\n")
}

// applyL2 runs a `bash -s -- disunified-l2` script.
func (f *FixtureRunner) applyL2(script string) error {
	in := f.l2Inst()
	if !in.present {
		return fmt.Errorf("disunified-l2: the capture has no l2d section")
	}
	// taken: the config l2d took in this script (a reload or a restart
	// makes it read l2.json as it is then, and name it in l2dConfTaken).
	taken := ""
	for _, line := range strings.Split(script, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "" || line == "set -e":
		case confTakenRe.MatchString(line):
			// The switch would wait up to 5 s and go on; a test wants the
			// wait to end at once, on a config l2d was given in this script.
			if d := confTakenRe.FindStringSubmatch(line)[1]; d != taken {
				return fmt.Errorf("disunified-l2: waiting for l2d to take config %s, which it was not given (it took %q)", d[:12], taken)
			}
		case installRe.MatchString(line):
			m := installRe.FindStringSubmatch(line)
			body, err := base64.StdEncoding.DecodeString(m[1])
			if err != nil {
				return fmt.Errorf("%s: %v", m[3], err)
			}
			f.L2Files[m[3]] = string(body)
			if m[3] == dot1xSecretPath {
				has := true
				in.Dot1XSecret = &has
				continue
			}
			if m[3] == l2ConfPath {
				var c l2Conf
				if err := json.Unmarshal(body, &c); err != nil {
					return fmt.Errorf("%s: %v", l2ConfPath, err)
				}
				in.Conf = &c
				continue
			}
			if in.Leave != nil && in.Leave.PreCheck != "" && m[3] == in.Leave.PreCheck {
				// the platform's reboot pre-check (§11.47): never one that is not ours
				if in.Leave.PreCheckSHA != "" && !in.Leave.PreCheckOurs {
					return fmt.Errorf("disunified-l2: %s overwritten, and it was not the bridge's", m[3])
				}
				in.Leave.PreCheckSHA = sha(string(body))
				in.Leave.PreCheckOurs = strings.Contains(string(body), leaveMarker)
				continue
			}
			in.Files[m[3]] = sha(string(body))
		case line == "sudo systemctl reenable disunified-leave >/dev/null 2>&1":
			if in.Files[leaveUnitPath] == "" {
				return fmt.Errorf("Failed to enable unit: Unit file disunified-leave.service does not exist.")
			}
		case line == "sudo systemctl start --no-block disunified-leave":
			if in.Files[leaveUnitPath] == "" {
				return fmt.Errorf("Failed to start disunified-leave.service: Unit disunified-leave.service not found.")
			}
			if in.Leave == nil {
				in.Leave = &l2Leave{}
			}
			in.Leave.Unit = "active"
		case line == "sudo rm -f "+dot1xSecretPath:
			delete(f.L2Files, dot1xSecretPath)
			has := false
			in.Dot1XSecret = &has
		case line == "sudo systemctl daemon-reload", line == "sudo systemctl enable disunified-l2d >/dev/null 2>&1":
		case line == "sudo systemctl stop disunified-l2d-deadman.timer >/dev/null 2>&1 || true":
			in.Deadman = "inactive"
		case strings.HasPrefix(line, "sudo systemd-run --quiet --unit=disunified-l2d-deadman "):
			if in.Deadman == "active" {
				return fmt.Errorf("Unit disunified-l2d-deadman.timer already exists")
			}
			in.Deadman = "active"
		case line == "sudo systemctl restart disunified-l2d":
			if in.Files[l2dPath] == "" || in.Files[l2dUnitPath] == "" {
				return fmt.Errorf("Unit disunified-l2d.service not found")
			}
			in.Service = "active"
			taken = sha(f.L2Files[l2ConfPath])
		case line == holdSet:
			if in.Hold == nil {
				return fmt.Errorf("disunified-l2: the capture has no hold state")
			}
			in.Hold.Running = "enabled"
			if f.HoldPatch {
				in.Hold.Instance = "oid:0x100000000099f"
			}
		case line == holdDel:
			if in.Hold == nil {
				return fmt.Errorf("disunified-l2: the capture has no hold state")
			}
			in.Hold.Running, in.Hold.Instance = "", ""
		case line == holdGone:
			if in.Hold != nil && in.Hold.Instance != "" {
				return fmt.Errorf("disunified-l2: the holding instance outlived its row")
			}
		case line == configSave:
			if in.Hold != nil {
				in.Hold.Saved = in.Hold.Running
			}
		case line == "sudo systemctl reload disunified-l2d":
			if in.Service != "active" {
				return fmt.Errorf("disunified-l2d.service is not active, cannot reload")
			}
			taken = sha(f.L2Files[l2ConfPath])
		default:
			return fmt.Errorf("disunified-l2: unexpected line %q", line)
		}
	}
	if in.Conf != nil && in.Service == "active" && in.Mstpd != "" && in.Conf.STP.Enabled {
		in.STPState = "2"
	}
	f.setL2Inst(in)
	return nil
}

// buildMstpd models the transient build unit having run to its end.
func (f *FixtureRunner) buildMstpd(script string) error {
	in := f.l2Inst()
	if !in.Docker {
		return fmt.Errorf("docker: command not found")
	}
	if !strings.Contains(script, "sudo systemd-run --quiet --collect --unit=disunified-mstpd-build /bin/sh "+mstpdBuildIn+"/host.sh") {
		return fmt.Errorf("disunified-mstpd-build: the build is not started in its own unit")
	}
	if f.BuildFails {
		in.Build = "failed: wget: bad address 'github.com'"
	} else {
		in.Build, in.Mstpd = "ok", mstpdVersion+"-"
	}
	f.setL2Inst(in)
	return nil
}

// buildHostapd models hostapd's transient build unit having run to its end.
func (f *FixtureRunner) buildHostapd(script string) error {
	in := f.l2Inst()
	if !in.Docker {
		return fmt.Errorf("docker: command not found")
	}
	if !strings.Contains(script, "sudo systemd-run --quiet --collect --unit=disunified-hostapd-build /bin/sh "+hostapdBuildIn+"/host.sh") {
		return fmt.Errorf("disunified-hostapd-build: the build is not started in its own unit")
	}
	v := "hostapd v" + hostapdVersion
	in.HostapdBuild, in.Hostapd = "ok", &v
	f.setL2Inst(in)
	return nil
}

// l2Check answers l2CheckCommand: mstpd runs while the daemon is up with
// spanning tree on (and the fresh connection reaches the switch at all).
func (f *FixtureRunner) l2Check() string {
	in := f.l2Inst()
	if in.Service == "active" && in.Conf != nil && in.Conf.STP.Enabled && in.Mstpd != "" && !f.STPCutsUplink {
		return "running\n"
	}
	return "\n"
}
