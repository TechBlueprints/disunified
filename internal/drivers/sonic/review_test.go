package sonic

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/TechBlueprints/disunified/internal/sshrun"
)

// refusing is a switch whose CLI refuses every batch line holding what: the
// lines before it run, the rest does not, and the batch's exit trap does.
type refusing struct {
	sshrun.Runner
	what, msg string
}

func (f *refusing) Run(ctx context.Context, command, stdin string) (string, error) {
	if command != batchCommand || f.what == "" {
		return f.Runner.Run(ctx, command, stdin)
	}
	lines := strings.Split(stdin, "\n")
	for i, l := range lines {
		if strings.Contains(l, f.what) && !strings.HasPrefix(l, "trap ") {
			// The fixture refuses a command it does not know, as the CLI would.
			if out, err := f.Runner.Run(ctx, command, strings.Join(append(lines[:i:i], "sudo config refused"), "\n")+"\n"); err != nil {
				return out, fmt.Errorf("exit status 2: %s", f.msg)
			}
			return "", errors.New("the fixture took the refused line")
		}
	}
	return f.Runner.Run(ctx, command, stdin)
}

// flaky fails the next n commands that match before they reach the switch.
type flaky struct {
	sshrun.Runner
	match func(command string) bool
	n     int
}

func (f *flaky) Run(ctx context.Context, command, stdin string) (string, error) {
	if f.n > 0 && f.match(command) {
		f.n--
		return "", errors.New("exit status 1: Error response from daemon: container is not running")
	}
	return f.Runner.Run(ctx, command, stdin)
}

// One value the switch refuses keeps neither the guard nor the rules off.
func TestARefusedSettingDoesNotStopTheRules(t *testing.T) {
	r := newCPURig(t)
	ctx := context.Background()
	if _, err := r.c.EnsureVLANs(ctx, []int{1, 2, 69}); err != nil {
		t.Fatal(err)
	}
	r.c.r = &refusing{Runner: r.c.r, what: "config snmp community add", msg: "FAILED: SNMP community string"}
	on := true
	r.collect()
	_, err := r.c.ApplyDevice(ctx, devicemodel.DeviceDesired{
		SNMPSet: true, SNMPCommunity: "lab@example",
		DHCPSnooping: &on, DHCPGuards: guardsOf(ecsPush(t, "system_cfg-ecs-dhcp-snoop.txt")),
		IPACLSet: true, IPACLs: ipACLsOf(ecsPush(t, "system_cfg-ecs-acl.txt")),
	})
	if err == nil {
		t.Error("the refused community was not reported")
	}
	r.collect()
	if len(r.c.state.rulesOf(guardTable)) == 0 || len(r.c.state.rulesOf(ipACLTable)) == 0 {
		t.Errorf("tables on the switch: %v", r.c.state.aclTables)
	}
}

// What the routing batch wrote is the driver's even if the DHCP server step
// after it fails, so that routing off takes it away again.
func TestRoutingIsRecordedWhenTheDHCPServerFails(t *testing.T) {
	r := rig20261106(t, fixtureL3)
	ctx := context.Background()
	if err := r.c.runBatch(ctx, []string{"sudo config vlan add 4040", "sudo config vlan member add 4040 Ethernet0"}); err != nil {
		t.Fatal(err)
	}
	d := transitDesired()
	d.L3Interfaces = append(d.L3Interfaces, devicemodel.L3Interface{Name: "dui-l3-test", VLAN: 3999, Address: "198.18.3.1/24",
		DHCP: devicemodel.L3DHCP{Mode: "server", Start: "198.18.3.100", End: "198.18.3.199", Router: "198.18.3.1", DNS: []string{"198.18.3.1"}, LeaseSecs: 86400}})
	r.c.r = &flaky{Runner: r.c.r, n: 1, match: func(c string) bool { return strings.HasPrefix(c, dhcpdCommand) }}
	r.collect()
	if _, err := r.c.ApplyDevice(ctx, d); err == nil {
		t.Fatal("the failed DHCP server was not reported")
	}
	if m := r.c.managedL3; m.Hop != "198.18.253.1" || len(m.Addrs) != 2 || len(m.DHCPd) != 0 {
		t.Errorf("record after the failure: %+v", m)
	}
	r.collect()
	if _, err := r.c.ApplyDevice(ctx, d); err != nil || len(r.c.managedL3.DHCPd) != 1 {
		t.Errorf("next cycle: %v, %+v", err, r.c.managedL3)
	}
	r.collect()
	if _, err := r.c.ApplyDevice(ctx, devicemodel.DeviceDesired{L3Set: true}); err != nil {
		t.Errorf("routing off: %v", err)
	}
	r.collect()
	if row := r.c.state.routes["default|0.0.0.0/0"]; strings.Contains(row["nexthop"], "198.18.253.1") || !r.c.managedL3.empty() {
		t.Errorf("after routing off: default route %v, record %+v", row, r.c.managedL3)
	}
}

// A port the loop withholds keeps its isolation and its allowed MACs.
func TestAWithheldPortKeepsItsIsolationAndMACs(t *testing.T) {
	r := rig20261106(t, fixtureSplitDAC)
	base := r.baseline()
	r.apply(base)
	r.collect()
	feat := base
	for i, mac := range map[int]string{5: "02:00:00:00:05:01", 26: "02:00:00:00:26:01"} {
		feat = edit(feat, i, func(d *devicemodel.PortDesired) {
			d.Isolation, d.PortSecurity, d.AllowedMACs = true, true, []string{mac}
		})
	}
	r.apply(feat)
	r.collect()
	var without []devicemodel.PortDesired
	for _, d := range feat {
		if d.Index != 26 {
			without = append(without, d)
		}
	}
	if got, _ := r.apply(without); len(got) != 0 {
		t.Errorf("wrote %q", got)
	}
	r.collect()
	if st := r.c.state; !st.pf.iso["Ethernet100"] || st.pf.fdb["vlan4094:02:00:00:00:26:01"] != "Ethernet100" {
		t.Errorf("isolation %v, static entries %v", keysOf(st.pf.iso), st.pf.fdb)
	}
}

// A refused breakout puts the other ports' rows back.
func TestARefusedBreakoutLeavesTheOtherPortsAsTheyWere(t *testing.T) {
	r := rig20261106(t, fixtureSplitDAC)
	base := r.baseline()
	r.apply(base)
	r.collect()
	feat := edit(base, 5, func(d *devicemodel.PortDesired) {
		d.EgressKbps, d.PortSecurity, d.AllowedMACs = 100000, true, []string{"02:00:00:00:05:01"}
	})
	r.apply(feat)
	r.collect()
	learn, qos, sched := r.c.state.port["Ethernet16"]["learn_mode"], r.c.state.pf.qos["Ethernet16"], len(r.c.state.pf.sched)
	if learn == "" || qos == "" {
		t.Fatalf("setup: learn_mode %q, shaper %q", learn, qos)
	}
	r.c.r = &refusing{Runner: r.c.r, what: "config interface breakout", msg: "Dependencies Exist. No further action will be taken"}
	if _, err := r.c.ApplyPorts(context.Background(), speedOf(feat, 26, 25000)); err == nil {
		t.Fatal("the refused breakout was not reported")
	}
	r.collect()
	if st := r.c.state; st.port["Ethernet16"]["learn_mode"] != learn || st.pf.qos["Ethernet16"] != qos || len(st.pf.sched) != sched {
		t.Errorf("port 5: learn_mode %q (was %q), shaper %q (was %q), profiles %v", st.port["Ethernet16"]["learn_mode"], learn, st.pf.qos["Ethernet16"], qos, st.pf.sched)
	}
}

// The same in a real shell: the trap runs on a failure and not after success,
// and the batch still ends in the refused command's status.
func TestPutBackTrapInAShell(t *testing.T) {
	for _, tc := range []struct{ middle, want string }{{"false", "back\n"}, {"true", "end\n"}} {
		dir := t.TempDir()
		sudo := "#!/bin/sh\nshift 0\nexec \"$@\"\n"
		if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte(sudo), 0o755); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("bash", "-s")
		cmd.Stdin = strings.NewReader("set -e\n" + putBackTrap([]string{"false", "sh -c " + sshrun.ShellQuote("echo 'back' > "+dir+"/out")}) +
			"\n" + tc.middle + "\n" + putBackDone + "\necho end > " + dir + "/out\n")
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"))
		err := cmd.Run()
		out, _ := os.ReadFile(filepath.Join(dir, "out"))
		if string(out) != tc.want || (err != nil) != (tc.middle == "false") {
			t.Errorf("%s: out %q, err %v", tc.middle, out, err)
		}
	}
}

// installFile's failure ends the batch, and the old file stays.
func TestInstallFileFailureEndsTheBatch(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte("#!/bin/sh\necho 'No space left on device' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("bash", "-s")
	cmd.Stdin = strings.NewReader("set -e\n" + installFile(dot1xSecretPath, "0600", "0123456789abcdef\n") + "\necho the next step runs\n")
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "TMPDIR="+dir)
	out, err := cmd.CombinedOutput()
	if err == nil || strings.Contains(string(out), "next step") {
		t.Errorf("err %v, output %s", err, out)
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "tmp*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

// On the switch itself: a move cut short after the old address went is
// finished by the next cycle, in the same run and after a restart.
func TestALocalMoveCutShortIsFinished(t *testing.T) {
	for _, restart := range []bool{false, true} {
		r, _, old := probeRig(t, nil)
		r.c.StateDir = t.TempDir()
		ctx := context.Background()
		d := devicemodel.AddressDesired{IP: "192.0.2.200", PrefixLen: 16, Gateway: r.system().Gateway}
		healthy := r.c.r
		r.c.r = &refusing{Runner: healthy, what: "sudo config save -y", msg: "signal: killed"}
		if _, err := r.c.ApplyAddress(ctx, d); err == nil {
			t.Fatal("the cut move was reported as done")
		}
		r.c.r = healthy
		c := r.c
		if restart {
			c = NewCollector(healthy)
			c.StateDir, c.Dial, c.configHost, c.Probe, c.ProbeAddr = r.c.StateDir, old, old, r.c.Probe, r.c.ProbeAddr
			if err := c.loadManaged(); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := c.Collect(ctx); err != nil {
			t.Fatal(err)
		}
		n := len(r.fr.Commands)
		if _, err := c.ApplyAddress(ctx, d); err != nil {
			t.Errorf("restart %v: %v", restart, err)
		}
		if got := r.fr.Commands[n:]; len(got) != 1 || got[0] != save || c.CurrentAddress() != "192.0.2.200" || c.pendingDial != "" {
			t.Errorf("restart %v: wrote %q, address %s, pending %q", restart, got, c.CurrentAddress(), c.pendingDial)
		}
	}
}

// A move whose first batch is refused half-way leaves nothing behind.
func TestARefusedFirstAddressBatchIsUndone(t *testing.T) {
	r, _, old := probeRig(t, nil)
	ctx := context.Background()
	gw := r.system().Gateway
	r.c.r = &refusing{Runner: r.c.r, what: "dns nameserver add", msg: "Error: nameserver is already configured"}
	_, err := r.c.ApplyAddress(ctx, devicemodel.AddressDesired{IP: "192.0.2.200", PrefixLen: 16, Gateway: "192.0.2.254", DNS: []string{"192.0.2.53"}})
	if err == nil || !strings.Contains(err.Error(), "already configured") {
		t.Fatalf("err = %v", err)
	}
	r.collect()
	sys := r.system()
	for _, a := range sys.Addresses {
		if a.IP == "192.0.2.200" {
			t.Errorf("the new address is still on %s", a.Iface)
		}
	}
	if r.c.CurrentAddress() != old || sys.Gateway != gw || strings.Contains(r.c.state.routes["default|0.0.0.0/0"]["nexthop"], "192.0.2.254") {
		t.Errorf("address %s, gateway %s, default route %v", r.c.CurrentAddress(), sys.Gateway, r.c.state.routes["default|0.0.0.0/0"])
	}
}

// A load of the BGP file that never reached FRR is tried again, a removal too.
func TestBGPLoadIsRetriedAfterAPassingFault(t *testing.T) {
	r := rig20261106(t, fixtureBGP)
	ctx := context.Background()
	f := &flaky{Runner: r.c.r, match: func(c string) bool { return c == bgpCommand }}
	r.c.r = f
	for _, tc := range []struct {
		push string
		runs bool
	}{{"system_cfg-dx010-bgp-1-enabled.txt", true}, {"system_cfg-dx010-bgp-2-disabled.txt", false}} {
		f.n = 1
		d := bgpDesired(t, tc.push)
		if _, err := r.c.ApplyDevice(ctx, d); err == nil {
			t.Errorf("%s: the failed load was not reported", tc.push)
		}
		r.collect()
		if _, err := r.c.ApplyDevice(ctx, d); err != nil {
			t.Errorf("%s: %v", tc.push, err)
		}
		r.collect()
		if got := r.c.state.frrBGP["router bgp 65010"]; got != tc.runs {
			t.Errorf("%s: router runs %v", tc.push, got)
		}
	}
}

// A file FRR took but for one line is loaded again once a restarted bgp
// container has lost what it took -- once per restart.
func TestAPartlyRefusedBGPFileComesBackAfterARestart(t *testing.T) {
	r := rig20261106(t, fixtureBGP)
	ctx := context.Background()
	on := bgpDesired(t, "system_cfg-dx010-bgp-1-enabled.txt")
	r.fr.BGPRefuse = "line 5: % Unknown command[4]:  neighbor 198.51.100.2 frobnicate"
	cycle := func() {
		t.Helper()
		r.collect()
		if _, err := r.c.ApplyDevice(ctx, on); err != nil {
			t.Fatal(err)
		}
	}
	cycle()
	r.fr.UseSection("frr_bgp", "ip prefix-list LOCAL_VLAN_IPV4_PREFIX\nrouter bgp 65010\nroute-map DUI-TEST-IN")
	r.fr.BGPFiles = nil
	cycle()
	r.fr.UseSection("frr_bgp", "ip prefix-list LOCAL_VLAN_IPV4_PREFIX")
	for i := 0; i < 3; i++ {
		cycle()
	}
	if got := strings.Count(r.log.String(), "refused part"); got != 2 {
		t.Errorf("%d loads, want the first and one after the restart:\n%s", got, r.log.String())
	}
}

// What the ACL hold protects on the switch itself is the controller's answers,
// not SSH.
func TestIPRulesNeverCutTheControllersAnswers(t *testing.T) {
	to := func(port, lo, hi int) devicemodel.IPACLEnd {
		return devicemodel.IPACLEnd{CIDR: "192.0.2.0/24", Port: port, PortMin: lo, PortMax: hi}
	}
	allow := func(d devicemodel.IPACLEnd) devicemodel.IPACL {
		return devicemodel.IPACL{Name: "allow", Permit: true, Protocol: "tcp", Dst: d}
	}
	block := func(d devicemodel.IPACLEnd) devicemodel.IPACL {
		return devicemodel.IPACL{Name: "block", Protocol: "tcp", Dst: d}
	}
	ctl, ssh := controllerFlow("192.0.2.1:8080"), sshFlow("192.0.2.1")
	for _, tc := range []struct {
		name          string
		rules         []devicemodel.IPACL
		onSwitch, far bool // held
	}{
		{"high ports", []devicemodel.IPACL{block(to(0, 1024, 65535))}, true, false},
		{"everything", []devicemodel.IPACL{block(to(0, 0, 0))}, true, true},
		{"SSH", []devicemodel.IPACL{block(to(22, 0, 0))}, false, true},
		{"SSH allowed, the rest blocked", []devicemodel.IPACL{allow(to(22, 0, 0)), block(to(0, 0, 0))}, true, false},
		{"high ports allowed, the rest blocked", []devicemodel.IPACL{allow(to(0, 1024, 65535)), block(to(0, 0, 0))}, false, true},
		{"the controller's port", []devicemodel.IPACL{{Name: "src", Src: devicemodel.IPACLEnd{Port: 8080}}}, true, false},
		{"another host", []devicemodel.IPACL{{Name: "src", Src: devicemodel.IPACLEnd{CIDR: "198.51.100.0/24"}}}, false, false},
	} {
		for _, f := range []struct {
			flow mgmtFlow
			held bool
		}{{ctl, tc.onSwitch}, {ssh, tc.far}} {
			if why := cutsManagement(tc.rules, f.flow, []string{"192.0.2.10"}); (why != "") != f.held {
				t.Errorf("%s, %s: held %v (%s)", tc.name, f.flow.what, !f.held, why)
			}
		}
	}
}

// failedSave runs a batch up to its config save, which fails.
type failedSave struct{ sshrun.Runner }

func (f *failedSave) Run(ctx context.Context, command, stdin string) (string, error) {
	before, _, ok := strings.Cut(stdin, saveCommand)
	if command != batchCommand || !ok {
		return f.Runner.Run(ctx, command, stdin)
	}
	out, err := f.Runner.Run(ctx, command, before)
	if err == nil {
		err = errors.New("exit status 1: No space left on device")
	}
	return out, err
}

// No light is a reading; "nan" is none.
func TestNumbersThatAreNone(t *testing.T) {
	for _, s := range []string{"nan", "inf", "-inf", "N/A"} {
		if v, ok := atof(s); ok {
			t.Errorf("atof(%q) = %v", s, v)
		}
	}
	if v := dBm("-inf"); !math.IsInf(v, -1) {
		t.Errorf("dBm(-inf) = %v", v)
	}
	if v := dBm("nan"); v != 0 {
		t.Errorf("dBm(nan) = %v", v)
	}
}
