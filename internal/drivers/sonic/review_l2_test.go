package sonic

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

func l2dBench(t *testing.T, args ...string) map[string]string {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	args = append([]string{"-I", filepath.Join("testdata", args[0]), "l2d.py"}, args[1:]...)
	out, err := exec.Command(py, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	steps := map[string]string{}
	for _, s := range strings.Split(string(out), "STEP ")[1:] {
		name, body, _ := strings.Cut(s, "\n")
		steps[name] = body
	}
	return steps
}

// A settings file that cannot be read never means "everything off".
func TestL2dKeepsItsSettingsOverABadFile(t *testing.T) {
	steps := l2dBench(t, "l2d_conf.py", t.TempDir())
	const kept = "PASS stp=True dot1x=True\n"
	for step, want := range map[string]string{
		"good":      "UP\n" + kept + "TAKEN\n",
		"empty":     kept + kept,
		"cut short": kept + kept,
		"a list":    kept + kept,
		"off":       "DOWN disabled by the controller\nPASS stp=False dot1x=False\nTAKEN\n",
	} {
		if steps[step] != want {
			t.Errorf("%s:\n%swant\n%s", step, steps[step], want)
		}
	}
	if s := steps["missing"]; strings.Count(s, "LOG ") != 1 || strings.Count(s, kept) != 2 || strings.Contains(s, "DOWN") {
		t.Errorf("missing:\n%s", s)
	}
	if s := steps["good again"]; !strings.Contains(s, "can be read again") || !strings.Contains(s, "TAKEN") {
		t.Errorf("good again:\n%s", s)
	}
	s := steps["started without"]
	first, rest, _ := strings.Cut(s, "QUIET\n")
	if strings.Contains(first, "RELEASE") || strings.Contains(s, "DOWN") || !strings.HasPrefix(rest, "RELEASE no settings") || !strings.Contains(rest, "UP\n"+kept) {
		t.Errorf("started without:\n%s", s)
	}
}

// 802.1X hosts lose their access with what let them in.
func TestL2dRevokesDot1XHosts(t *testing.T) {
	steps := l2dBench(t, "l2d_dot1x.py", dot1xFixture)
	s := steps["always unauthorized"]
	if !strings.Contains(s, `STATE before ["0`) || !strings.Contains(s, `STATE after ["", []]`) || !strings.Contains(s, `STATE authenticating again ["", []]`) {
		t.Errorf("always unauthorized:\n%s", s)
	}
	s = steps["authenticator replaced"]
	if !strings.Contains(s, `STATE before ["0`) || !strings.Contains(s, `STATE after ["", []]`) || !strings.Contains(s, "CTRL NEW_STA ") {
		t.Errorf("authenticator replaced:\n%s", s)
	}
}

func collectL2(r *l2Rig) {
	r.t.Helper()
	if _, err := r.c.Collect(context.Background()); err != nil {
		r.t.Fatal(err)
	}
}

func withMstpd(fr *FixtureRunner) {
	in := fr.l2Inst()
	in.Mstpd = mstpdVersion + "-"
	fr.setL2Inst(in)
}

// The dead-man timer goes as soon as the switch passes the check, also when
// the enable itself had given up waiting.
func TestALateSpanningTreeCancelsItsTimer(t *testing.T) {
	r := newL2Rig(t, func(fr *FixtureRunner) {
		withMstpd(fr)
		fr.STPCutsUplink = true
	})
	if _, err := r.push(rstp, r.ports(nil)); err == nil || r.inst().Deadman != "active" {
		t.Fatalf("first enable: %v, timer %s", err, r.inst().Deadman)
	}
	r.fr.STPCutsUplink = false
	collectL2(r)
	cmds, err := r.push(rstp, r.ports(nil))
	if err != nil || r.inst().Deadman != "inactive" {
		t.Errorf("reconcile: %v, timer %s, commands %q", err, r.inst().Deadman, cmds)
	}
	collectL2(r)
	if cmds, err := r.push(rstp, r.ports(nil)); err != nil || len(cmds) != 0 {
		t.Errorf("settled: %v, %q", err, cmds)
	}
}

// A secrets file the switch lost is written again.
func TestALostSecretsFileIsWrittenAgain(t *testing.T) {
	r := dot1xRig(t, nil)
	if _, err := r.push(rstp, r.ports(nil)); err != nil {
		t.Fatal(err)
	}
	ds := r.ports(func(d *devicemodel.PortDesired) {
		if d.Index == 30 {
			d.Dot1X = devicemodel.Dot1XAuto
		}
	})
	if _, err := r.push(dot1xDevice(true), ds); err != nil {
		t.Fatal(err)
	}
	delete(r.fr.L2Files, dot1xSecretPath)
	in, no := r.inst(), false
	in.Dot1XSecret = &no
	r.fr.setL2Inst(in)
	collectL2(r)
	if _, err := r.push(dot1xDevice(true), ds); err != nil || r.fr.L2Files[dot1xSecretPath] == "" {
		t.Errorf("err %v, file %q", err, r.fr.L2Files[dot1xSecretPath])
	}
	n := len(r.fr.L2Scripts)
	collectL2(r)
	if _, err := r.push(dot1xDevice(true), ds); err != nil || len(r.fr.L2Scripts) != n {
		t.Errorf("settled: %v, %d more scripts", err, len(r.fr.L2Scripts)-n)
	}
}

// No port in the push: the config is written once.
func TestL2SettlesWithoutPorts(t *testing.T) {
	r := newL2Rig(t, withMstpd)
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		collectL2(r)
		n := len(r.fr.L2Scripts)
		if _, err := r.c.ApplyDevice(ctx, rstp); err != nil {
			t.Fatal(err)
		}
		if _, err := r.c.ApplyPorts(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if got := len(r.fr.L2Scripts) - n; i > 0 && got != 0 {
			t.Errorf("cycle %d: %d scripts", i+1, got)
		}
	}
}

func TestSTPWithoutPortWritesIsSaid(t *testing.T) {
	r := newL2Rig(t, withMstpd)
	for i := 0; i < 2; i++ {
		if _, err := r.c.ApplyDevice(context.Background(), rstp); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(r.log.String(), "control.ports off") {
		t.Errorf("log:\n%s", r.log.String())
	}
}

// One name that does not resolve deletes no time server.
func TestAnUnresolvedNameDeletesNoServer(t *testing.T) {
	r := rig20261106(t, fixtureL3)
	ctx := context.Background()
	r.c.Resolve = func(string) (string, error) { return "", errors.New("no such host") }
	if _, err := r.c.ApplyDevice(ctx, devicemodel.DeviceDesired{ManageNTP: true, NTPServers: []string{"192.0.2.10", "192.0.2.11"}}); err != nil {
		t.Fatal(err)
	}
	r.collect()
	if _, err := r.c.ApplyDevice(ctx, devicemodel.DeviceDesired{ManageNTP: true, NTPServers: []string{"time.example.net"}}); err != nil {
		t.Fatal(err)
	}
	r.collect()
	if !r.c.state.ntp["192.0.2.10"] || !r.c.state.ntp["192.0.2.11"] {
		t.Errorf("servers left: %v", r.c.state.ntp)
	}
}

// A batch whose save alone failed is saved at the next cycle, once.
func TestAFailedSaveIsRepeated(t *testing.T) {
	r := rig20261106(t, fixtureL3)
	ctx := context.Background()
	healthy, d := r.c.r, devicemodel.DeviceDesired{ManageNTP: true, NTPServers: []string{"192.0.2.10"}}
	r.c.r = &failedSave{Runner: healthy}
	if _, err := r.c.ApplyDevice(ctx, d); err == nil {
		t.Fatal("the failed save was not reported")
	}
	r.c.r = healthy
	for i, want := range []int{1, 0} {
		r.collect()
		n := len(r.fr.Commands)
		if _, err := r.c.ApplyDevice(ctx, d); err != nil {
			t.Fatal(err)
		}
		saves := 0
		for _, c := range r.fr.Commands[n:] {
			if c == save {
				saves++
			}
		}
		if saves != want {
			t.Errorf("cycle %d: %d saves, want %d: %q", i+1, saves, want, r.fr.Commands[n:])
		}
	}
}

// Neither the old nor the new community is in an error, and the error still
// says whether the switch went away.
func TestNoCommunityInAnError(t *testing.T) {
	r := rig20261106(t, fixtureL3)
	ctx := context.Background()
	if _, err := r.c.ApplyDevice(ctx, devicemodel.DeviceDesired{SNMPSet: true, SNMPCommunity: "old-community-1"}); err != nil {
		t.Fatal(err)
	}
	r.collect()
	r.c.r = &refusing{Runner: r.c.r, what: "config clock timezone", msg: "SNMP community new-community-2 added\nSNMP community old-community-1 removed"}
	_, err := r.c.ApplyDevice(ctx, devicemodel.DeviceDesired{SNMPSet: true, SNMPCommunity: "new-community-2", Timezone: "EST5EDT,M3.2.0,M11.1.0"})
	if err == nil || strings.Contains(err.Error(), "community-1") || strings.Contains(err.Error(), "community-2") {
		t.Errorf("err = %v", err)
	}
	if got := redact(context.DeadlineExceeded, "x"); !errors.Is(got, context.DeadlineExceeded) {
		t.Error("the redacted error hides what it wraps")
	}
}
