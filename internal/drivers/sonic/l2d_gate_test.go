package sonic

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// stpBootObjects is the DX010's boot of 2026-12-03 reduced to the order in
// which the chip got what spanning tree needs (bridge ports, VLAN members,
// LAG members created disabled and enabled 23 s later, the STP trap), each
// port's link and what mstpd did on it, ports relabelled
// (contrib/sonic-image/vs-stp-hold/stp-boot-objects.py; docs/drivers/sonic.md
// §11.46).
const stpBootObjects = "../../../docs/fixtures/sonic-igmp-202511.20261203-0d916cddb/stp-boot-objects-20261203.json"

// The gate's and the guard's constants as l2d.py has them (a change there
// changes what the tests below hold it to).
const (
	gateQuiet = 2.0
	gateMax   = 120.0
	settle    = 6.0
	// the model reads its own view of the chip every 0.1 s
	slack = 0.15
)

func runL2dGate(t *testing.T, scenario string) string {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	out, err := exec.Command(py, "-I", filepath.Join("testdata", "l2d_gate.py"), "l2d.py", stpBootObjects, scenario, t.TempDir()).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return string(out)
}

type gatePort struct {
	name, role                string
	link, complete, kfwd, opn float64 // -1: never
}

type gateRun struct {
	addbridge, required float64
	ports               []gatePort
	out                 string
}

var gatePortLine = regexp.MustCompile(`(?m)^PORT (\S+) role=(\S+) link=(\S+) complete=(\S+) kfwd=(\S+) open=(\S+)$`)

func gateNum(s string) float64 {
	if s == "-" {
		return -1
	}
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func parseGate(t *testing.T, out string) gateRun {
	t.Helper()
	r := gateRun{out: out}
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "ADDBRIDGE "); ok {
			r.addbridge = gateNum(v)
		}
		if v, ok := strings.CutPrefix(line, "REQUIRED "); ok {
			r.required = gateNum(v)
		}
	}
	for _, g := range gatePortLine.FindAllStringSubmatch(out, -1) {
		r.ports = append(r.ports, gatePort{g[1], g[2], gateNum(g[3]), gateNum(g[4]), gateNum(g[5]), gateNum(g[6])})
	}
	if len(r.ports) == 0 {
		t.Fatalf("no ports in the run:\n%s", out)
	}
	return r
}

// gateFaults: what the gate and the guard promise, broken.
//   - mstpd takes Bridge only after the chip holds what every port linked
//     then needs, and no later than the quiet period after that;
//   - nothing is opened in the chip before mstpd runs;
//   - a non-edge port's learning or forwarding reaches the chip only once
//     its objects have been complete for the settle time;
//   - an edge port's forwarding reaches the chip at once.
func gateFaults(r gateRun) []string {
	var f []string
	if r.addbridge < 0 {
		return []string{"mstpd never took Bridge"}
	}
	if r.addbridge < r.required+gateQuiet-slack {
		f = append(f, fmt.Sprintf("mstpd took Bridge at %.2f s, the chip complete only at %.2f s", r.addbridge, r.required))
	}
	if r.addbridge > r.required+gateQuiet+1.0 {
		f = append(f, fmt.Sprintf("mstpd took Bridge at %.2f s, %.2f s after the chip was complete", r.addbridge, r.addbridge-r.required))
	}
	for _, p := range r.ports {
		if p.opn < 0 {
			continue
		}
		if p.opn < r.addbridge {
			f = append(f, fmt.Sprintf("%s opened in the chip at %.2f s, before mstpd ran", p.name, p.opn))
		}
		if p.role == "edge" {
			if p.kfwd >= 0 && p.opn-p.kfwd > 0.1 {
				f = append(f, fmt.Sprintf("edge port %s held %.2f s", p.name, p.opn-p.kfwd))
			}
			continue
		}
		if p.complete < 0 || p.opn < p.complete+settle-slack {
			f = append(f, fmt.Sprintf("%s (%s) opened at %.2f s, its chip objects complete since %.2f s", p.name, p.role, p.opn, p.complete))
		}
	}
	return f
}

// The DX010's boot of 2026-12-03 under the gate: l2d starts at 18.98 s
// (after the switch create), mstpd only once the aggregates' members are
// enabled and the lane's VLAN members and the mappings are in (about 42 s)
// plus the quiet period. The aggregate that forwarded on its neighbour's
// agreement is held in the chip until its members have been enabled for the
// settle time; the edge ports forward at once; the others at mstpd's timers.
func TestL2dGateHoldsMstpdUntilTheChipIsComplete(t *testing.T) {
	src, err := os.ReadFile("l2d.py")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{fmt.Sprintf("GATE_QUIET = %.1f\n", gateQuiet), fmt.Sprintf("GATE_MAX = %.1f\n", gateMax),
		fmt.Sprintf("SETTLE = %.1f\n", settle)} {
		if !strings.Contains(string(src), c) {
			t.Errorf("l2d.py has no %q: the checks below assume it", c)
		}
	}
	r := parseGate(t, runL2dGate(t, "boot"))
	if f := gateFaults(r); len(f) > 0 {
		t.Errorf("%s\n%s", strings.Join(f, "\n"), r.out)
	}
	if r.required < 40 {
		t.Errorf("the model lost the late chip: complete at %.2f s\n%s", r.required, r.out)
	}
	held := false
	for _, p := range r.ports {
		if p.role == "agree" && p.kfwd >= 0 && p.opn > p.kfwd+1 {
			held = true
		}
	}
	if !held {
		t.Errorf("no agreed port was held by the settle guard (the case it is for):\n%s", r.out)
	}
	for _, want := range []string{"the chip complete after", "BPDUs 0 s after mstpd started", "BPDUs 10 s after",
		"BPDUs 30 s after", "first forwarding in the chip", "STPSTATE 1\n"} {
		if !strings.Contains(r.out, want) {
			t.Errorf("no %q in\n%s", want, r.out)
		}
	}
}

// Mutations: without the gate mstpd starts at l2d's start, 23 s before the
// aggregates can carry a BPDU (as on 2026-12-03); without the guard the
// agreed aggregate opens 0.3 s after mstpd starts.
func TestL2dGateMutationsFail(t *testing.T) {
	for _, sc := range []string{"boot-nogate", "boot-noguard"} {
		r := parseGate(t, runL2dGate(t, sc))
		if len(gateFaults(r)) == 0 {
			t.Errorf("%s: the run passes the gate's checks; they test nothing:\n%s", sc, r.out)
		}
	}
}

// One aggregate's members are never enabled in the chip: the gate starts
// mstpd at GATE_MAX with an ERR line naming them, the complete ports come
// back, and the aggregate never opens in the chip though mstpd's timers
// forward it in the kernel.
func TestL2dGateDeadlineFailsClosedPerPort(t *testing.T) {
	out := runL2dGate(t, "deadline")
	r := parseGate(t, out)
	start := 18.98
	if r.addbridge < start+gateMax-0.1 || r.addbridge > start+gateMax+1 {
		t.Errorf("mstpd took Bridge at %.2f s, want at the deadline (%.2f s)\n%s", r.addbridge, start+gateMax, out)
	}
	if !regexp.MustCompile(`(?m)^LOG ERR \S+ spanning tree: the chip not complete after 120 s .*missing: PortChannel_lag2: .*not enabled in the chip`).MatchString(out) {
		t.Errorf("no ERR line naming what is missing:\n%s", out)
	}
	opened := 0
	for _, p := range r.ports {
		switch {
		case p.name == "PortChannel_lag2" && p.opn >= 0:
			t.Errorf("the incomplete aggregate opened in the chip at %.2f s", p.opn)
		case p.name == "PortChannel_lag2" && p.kfwd < 0:
			t.Errorf("the model never forwarded the incomplete aggregate in the kernel: the test proves nothing")
		case p.name != "PortChannel_lag2" && p.opn >= 0:
			opened++
		}
	}
	if opened < len(r.ports)-1 {
		t.Errorf("only %d of the %d complete ports opened\n%s", opened, len(r.ports)-1, out)
	}
}

// An update of l2d restarts it with mstpd running (§11.5): no gate, no
// mstpd start or bridge add, no kernel state or stp_state written, and the
// chip's states written as they were -- forwarding ports forwarding at the
// first pass, nothing held.
func TestL2dGateNotOnARestartWithMstpdRunning(t *testing.T) {
	out := runL2dGate(t, "adopt")
	m := regexp.MustCompile(`ADOPT addbridge=(\d+) setkstate=(\d+) stp_state_writes=(\d+) writes=(\d+) forwarding=(\d+)`).FindStringSubmatch(out)
	if m == nil {
		t.Fatalf("no ADOPT line:\n%s", out)
	}
	if m[1] != "0" || m[2] != "0" || m[3] != "0" {
		t.Errorf("the restart touched spanning tree: %s\n%s", m[0], out)
	}
	if m[4] == "0" || m[5] == "0" {
		t.Errorf("the restart wrote no forwarding state (the chip's states must be written as they are): %s", m[0])
	}
	if !strings.Contains(out, "spanning tree adopted: the chip check finds 9 linked ports, every one complete (") {
		t.Errorf("no chip check logged after the adoption:\n%s", out)
	}
	for _, bad := range []string{"CHANGED ", "held back", "every port blocking"} {
		if strings.Contains(out, bad) {
			t.Errorf("%q after a restart with mstpd running:\n%s", bad, out)
		}
	}
}

// swss restarts: a new Bridge, the chip rebuilt in the boot's order, mstpd
// running without the bridge. l2d's "Bridge was recreated" pass goes
// through the gate: mstpd takes the new Bridge only once the rebuilt chip
// is complete.
func TestL2dGateAfterASwssRestart(t *testing.T) {
	out := runL2dGate(t, "swss")
	r := parseGate(t, out)
	if !strings.Contains(out, "Bridge was recreated") {
		t.Errorf("the restart was not seen:\n%s", out)
	}
	if r.addbridge < 100 {
		t.Fatalf("mstpd took the new Bridge at %.2f s, before the restart", r.addbridge)
	}
	if f := gateFaults(r); len(f) > 0 {
		t.Errorf("%s\n%s", strings.Join(f, "\n"), out)
	}
}
