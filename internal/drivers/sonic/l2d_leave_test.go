package sonic

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// Leaving before a planned stop (docs/drivers/sonic.md §11.47): every
// front-panel port down in the chip, confirmed, before syncd loses the chip.

const (
	leaveBefore = "leave-before.txt"
	leaveAfter_ = "leave-after.txt"
	// leaveCollect is collect.py on the lab VS with the hooks installed
	// (the pre-check ours, the unit active).
	leaveCollect = "collect-leave.txt"
)

// leaveDirs are the lab VS's captures, one per release of the kit's image.
var leaveDirs = map[string]string{
	"202511": "../../../docs/fixtures/sonic-vs-igmp-202511.20261203-0d916cddb/",
	"202611": "../../../docs/fixtures/sonic-vs-igmp-202611.20261229-5e4a038e9/",
}

// eachLeave runs f on every release's captures.
func eachLeave(t *testing.T, f func(t *testing.T, dir string)) {
	for name, dir := range leaveDirs {
		t.Run(name, func(t *testing.T) { f(t, dir) })
	}
}

// leaveRun runs testdata/l2d_leave.py and returns each step's lines.
func leaveRun(t *testing.T, dir string) map[string][]string {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	out, err := exec.Command(py, "-I", filepath.Join("testdata", "l2d_leave.py"), "l2d.py", dir+leaveBefore, dir+leaveAfter_).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	steps := map[string][]string{}
	cur := ""
	for _, line := range strings.Split(string(out), "\n") {
		if s, ok := strings.CutPrefix(line, "STEP "); ok {
			cur = s
			continue
		}
		if line != "" {
			steps[cur] = append(steps[cur], line)
		}
	}
	return steps
}

// leaveCaptured is the capture's ports orchagent has (CONFIG_DB PORT with an
// APPL_DB row) and their CONFIG_DB admin states.
func leaveCaptured(t *testing.T, dir string) (ports []string, admin map[string]string) {
	t.Helper()
	b, err := os.ReadFile(dir + leaveBefore)
	if err != nil {
		t.Fatal(err)
	}
	sec := map[string]string{}
	name := ""
	for _, line := range strings.SplitAfter(string(b), "\n") {
		if s, ok := strings.CutPrefix(line, "@@@ "); ok {
			name = strings.TrimSpace(s)
			continue
		}
		sec[name] += line
	}
	var cfg, appl map[string]map[string]string
	if err := json.Unmarshal([]byte(sec["cfg_port"]), &cfg); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(sec["appl_port"]), &appl); err != nil {
		t.Fatal(err)
	}
	admin = map[string]string{}
	for k, v := range cfg {
		p := strings.TrimPrefix(k, "PORT|")
		if appl["PORT_TABLE:"+p]["lanes"] != "" {
			ports = append(ports, p)
			admin[p] = v["admin_status"]
		}
	}
	num := func(p string) int { n, _ := strconv.Atoi(strings.TrimLeft(p, "Ethernet")); return n }
	sort.Slice(ports, func(i, j int) bool { return num(ports[i]) < num(ports[j]) })
	if len(ports) < 3 {
		t.Fatalf("the capture has %d ports", len(ports))
	}
	return ports, admin
}

func puts(lines []string) []string {
	var out []string
	for _, l := range lines {
		if strings.HasPrefix(l, "PUT ") {
			out = append(out, l)
		}
	}
	return out
}

func TestL2dLeaveTakesEveryPortDown(t *testing.T) {
	eachLeave(t, func(t *testing.T, dir string) {
		s := leaveRun(t, dir)
		ports, _ := leaveCaptured(t, dir)
		for _, l := range s[""] {
			if strings.HasPrefix(l, "AFTER-NOT-DOWN") {
				t.Errorf("the after-capture has a port still admin up in ASIC_DB: %s", l)
			}
		}
		lines := s["leave"]
		got := puts(lines)
		if len(got) != len(ports) {
			t.Errorf("%d writes for %d ports:\n%s", len(got), len(ports), strings.Join(lines, "\n"))
		}
		for _, p := range ports {
			if !has(lines, "PUT APPL_DB PORT_TABLE "+p+" admin_status=down") {
				t.Errorf("%s not taken down", p)
			}
		}
		for _, l := range got {
			if !strings.HasPrefix(l, "PUT APPL_DB PORT_TABLE ") {
				t.Errorf("a leave writes APPL_DB PORT_TABLE only (CONFIG_DB and the saved config keep the operator's setting): %s", l)
			}
		}
		for _, w := range []string{"RESULT done", "LOG INFO leave (reboot): " + strconv.Itoa(len(ports)) + " ports down in the chip in ", "MARK " + strings.Join(ports, ",")} {
			if !has(lines, w) {
				t.Errorf("missing %q:\n%s", w, strings.Join(lines, "\n"))
			}
		}
		if has(lines, "ASIC-UP ") {
			t.Errorf("a port left admin up in ASIC_DB:\n%s", strings.Join(lines, "\n"))
		}
	})
}

// A port the chip never confirms: the leave waits LEAVE_WAIT (8 s) and no
// longer, says which port, and lets the stop go on.
func TestL2dLeaveDeadline(t *testing.T) {
	eachLeave(t, func(t *testing.T, dir string) {
		lines := leaveRun(t, dir)["stuck"]
		if !has(lines, "RESULT partial") {
			t.Fatalf("want a partial leave:\n%s", strings.Join(lines, "\n"))
		}
		for _, l := range lines {
			if took, ok := strings.CutPrefix(l, "TOOK "); ok {
				if f, _ := strconv.ParseFloat(took, 64); f < 8 || f > 8.2 {
					t.Errorf("the wait took %s s, want 8", took)
				}
			}
		}
		if !has(lines, "LOG WARNING leave (stop): after 8.") || !strings.Contains(strings.Join(lines, "\n"), "not down in ASIC_DB (Ethernet8)") {
			t.Errorf("the warning should name the port:\n%s", strings.Join(lines, "\n"))
		}
	})
}

// No syncd (the chip already detached: the systemd stop after the reboot
// script's own leave), or a warm or fast restart (forwarding kept on
// purpose): nothing written.
func TestL2dLeaveNothingToDo(t *testing.T) {
	eachLeave(t, func(t *testing.T, dir string) {
		s := leaveRun(t, dir)
		for step, want := range map[string]string{"nosyncd": "RESULT nosyncd", "warm": "RESULT warm", "fast": "RESULT warm"} {
			if p := puts(s[step]); len(p) != 0 {
				t.Errorf("%s: wrote %q", step, p)
			}
			if !has(s[step], want) {
				t.Errorf("%s: want %q:\n%s", step, want, strings.Join(s[step], "\n"))
			}
		}
	})
}

// The running daemon: a leave's ports stay down while its syncd runs (as
// portmgrd copies CONFIG_DB's admin state up), a released hold does not
// bring one up; with syncd gone nothing happens; a leave whose syncd still
// runs after LEAVE_STALE is a stop that did not come -- the ports back to
// CONFIG_DB's admin state, a held port and an operator's admin down kept
// down; another syncd brings them back once APPL_DB has its ports again.
func TestL2dLeaveDaemon(t *testing.T) {
	eachLeave(t, func(t *testing.T, dir string) {
		s := leaveRun(t, dir)
		ports, admin := leaveCaptured(t, dir)
		check := func(step string, want, not []string) {
			t.Helper()
			lines := s[step]
			for _, w := range want {
				if !strings.Contains(strings.Join(lines, "\n"), w) {
					t.Errorf("%s: missing %q:\n%s", step, w, strings.Join(lines, "\n"))
				}
			}
			for _, n := range not {
				if has(lines, n) {
					t.Errorf("%s: unexpected %q:\n%s", step, n, strings.Join(lines, "\n"))
				}
			}
		}
		if p := puts(s["tick-leaving"]); len(p) != 1 || p[0] != "PUT APPL_DB PORT_TABLE Ethernet0 admin_status=down" {
			t.Errorf("tick-leaving: want Ethernet0 down again, got %q", p)
		}
		check("restore-leaving", []string{"PUT APPL_DB PORT_TABLE Ethernet4 admin_status=down"}, []string{"RUN ", "PUT APPL_DB PORT_TABLE Ethernet4 admin_status=up"})
		if p := puts(s["tick-nosyncd"]); len(p) != 0 {
			t.Errorf("tick-nosyncd: wrote %q", p)
		}
		check("tick-nosyncd", []string{"MARK Ethernet"}, []string{"MARK none"})

		var want []string
		for _, p := range ports {
			if p != "Ethernet8" && p != "Ethernet12" && admin[p] == "up" {
				want = append(want, "PUT APPL_DB PORT_TABLE "+p+" admin_status=up")
			}
		}
		check("tick-stale", append(want, "LOG WARNING leave over (the reboot did not happen: syncd still runs", "MARK none"),
			[]string{"PUT APPL_DB PORT_TABLE Ethernet8 ", "PUT APPL_DB PORT_TABLE Ethernet12 ", "RUN "})
		if len(puts(s["tick-stale"])) != len(want) {
			t.Errorf("tick-stale: %d writes, want %d", len(puts(s["tick-stale"])), len(want))
		}
		if p := puts(s["tick-newsyncd-noinit"]); len(p) != 0 {
			t.Errorf("tick-newsyncd-noinit: wrote %q before APPL_DB had its ports", p)
		}
		check("tick-newsyncd", []string{"LOG INFO leave over (syncd started again since the leave (stop))", "MARK none", "PUT APPL_DB PORT_TABLE Ethernet0 admin_status=up",
			"RUN systemctl start --no-block disunified-leave"}, nil)
		check("rejoin", []string{"LOG INFO leave over (by hand)", "held down still: Ethernet20", "MARK none"},
			[]string{"PUT APPL_DB PORT_TABLE Ethernet20 "})
	})
}

// --leave must never fail a stop: with the databases gone it logs and
// exits 0.
func TestL2dLeaveExitsZero(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	out, err := exec.Command(py, "-I", filepath.Join("testdata", "l2d_leave.py"), "l2d.py", "main-fail").CombinedOutput()
	if err != nil {
		t.Fatalf("exit: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "LOG ERR leave (reboot): failed:") {
		t.Errorf("the failure is not logged:\n%s", out)
	}
}

// The platform's reboot pre-check: `reboot` calls it with no argument and
// gets the leave; fast-reboot and its kin pass their name and get nothing;
// it exits 0 whatever l2d does, and with l2d absent.
func TestLeavePreCheck(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("sh not found")
	}
	dir := t.TempDir()
	calls := filepath.Join(dir, "calls")
	fake := filepath.Join(dir, "python3")
	// the fake python records its arguments and fails
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho \"$*\" >> "+calls+"\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	os.Mkdir(bin, 0o755)
	for name, body := range map[string]string{"timeout": "#!/bin/sh\nshift\nexec \"$@\"\n", "logger": "#!/bin/sh\nexit 0\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	l2dFile := filepath.Join(dir, "disunified-l2d")
	script := strings.Replace(leavePreCheckScript, "L2D=/usr/local/sbin/disunified-l2d", "L2D="+l2dFile, 1)
	script = strings.Replace(script, "PY=/usr/bin/python3", "PY="+fake, 1)
	if script == leavePreCheckScript {
		t.Fatal("the script's paths moved; update the test")
	}
	hook := filepath.Join(dir, "platform_reboot_pre_check")
	if err := os.WriteFile(hook, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		os.Remove(calls)
		cmd := exec.Command(sh, append([]string{hook}, args...)...)
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: exit %v (a non-zero status aborts the reboot)\n%s", args, err, out)
		}
		b, _ := os.ReadFile(calls)
		return strings.TrimSpace(string(b))
	}
	if got := run(); got != "" {
		t.Errorf("l2d absent: ran %q", got)
	}
	// an l2d from before the leave (a rolled-back bridge) would run as a
	// second daemon: not run
	if err := os.WriteFile(l2dFile, []byte("# l2d\ndef teardown():\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := run(); got != "" {
		t.Errorf("an l2d without --leave: ran %q", got)
	}
	if err := os.WriteFile(l2dFile, []byte("# l2d\ndef leave_main(why):\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := run(); got != l2dFile+" --leave reboot" {
		t.Errorf("reboot: ran %q, want the leave", got)
	}
	for _, a := range []string{"fast-reboot", "warm-reboot", "express-reboot", "fastfast-reboot"} {
		if got := run(a); got != "" {
			t.Errorf("%s: ran %q, want nothing (it keeps forwarding on purpose)", a, got)
		}
	}
	if !strings.Contains(leavePreCheckScript, leaveMarker) {
		t.Error("the script lacks the marker that makes it the bridge's to replace")
	}
}

// The hooks round trip: the bridge installs the leave unit and the
// platform's pre-check where none is, replaces only its own, and leaves a
// foreign pre-check alone with a warning; a second apply writes nothing.
func TestL2LeaveHooksInstalled(t *testing.T) {
	eachLeave(t, func(t *testing.T, dir string) {
		for _, c := range []struct {
			name      string
			edit      func(*l2Leave)
			install   bool
			unitStart bool
			warn      bool
		}{
			{"as captured (ours, current)", nil, false, false, false},
			{"none yet", func(lv *l2Leave) { lv.PreCheckSHA, lv.PreCheckOurs, lv.Unit = "", false, "inactive" }, true, true, false},
			{"ours, older", func(lv *l2Leave) { lv.PreCheckSHA = sha("old") }, true, false, false},
			// a swss restart under way: the unit is down by design and swss's
			// start (or l2d) brings it back; a start from here raced it
			{"swss restarting", func(lv *l2Leave) { lv.Unit, lv.Swss = "inactive", "deactivating" }, false, false, false},
			{"foreign", func(lv *l2Leave) { lv.PreCheckSHA, lv.PreCheckOurs = sha("vendor's"), false }, false, false, true},
		} {
			t.Run(c.name, func(t *testing.T) {
				r := newL2RigAt(t, dir+leaveCollect, false, func(fr *FixtureRunner) {
					fr.CurrentL2d()
					in := fr.l2Inst()
					if in.Leave == nil || in.Leave.PreCheck == "" {
						t.Fatal("the capture has no leave section")
					}
					if c.edit != nil {
						c.edit(in.Leave)
					}
					fr.setL2Inst(in)
				})
				pre := r.inst().Leave.PreCheck
				cmds, err := r.push(rstp, r.ports(nil))
				if err != nil {
					t.Fatal(err)
				}
				script := strings.Join(r.fr.L2Scripts, "\n")
				if got := strings.Contains(script, " "+pre+" "); got != c.install {
					t.Errorf("pre-check written: %v, want %v\n%s", got, c.install, script)
				}
				if got := strings.Contains(script, "sudo systemctl start --no-block disunified-leave"); got != c.unitStart {
					t.Errorf("unit started: %v, want %v", got, c.unitStart)
				}
				if strings.Contains(script, "restart disunified-leave") || strings.Contains(script, "stop disunified-leave") {
					t.Errorf("the leave unit's stop is the leave; never stopped or restarted:\n%s", script)
				}
				if got := strings.Contains(r.log.String(), "is not the bridge's"); got != c.warn {
					t.Errorf("warning: %v, want %v\n%s", got, c.warn, r.log.String())
				}
				if c.install && r.fr.L2Files[pre] != leavePreCheckScript {
					t.Errorf("the pre-check written is not the script")
				}
				if again, err := r.push(rstp, r.ports(nil)); err != nil || len(again) != 0 {
					t.Errorf("a second push wrote %q (%v); first %q", again, err, cmds)
				}
				if lv := r.inst().Leave; (lv.Unit == "active") != (lv.Swss == "active") {
					t.Errorf("the unit reads %q after the apply", lv.Unit)
				}
			})
		}
	})
}
