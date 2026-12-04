package sonic

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// The join (docs/drivers/sonic.md §11.48): at a start of spanning tree
// through the gate, the plain ports (front-panel bridge ports outside an
// aggregate) stay down in the chip until mstpd runs and the aggregates have
// settled, so no far end sees a linked port that says nothing. Run in the
// gate's model of the DX010's boot of 2026-12-03 (testdata/l2d_gate.py),
// whose front ports link TRAIN (1 s) after they are admin up with their far
// end there, and whose portmgrd copies CONFIG_DB's admin state up into
// APPL_DB 2 s into l2d's run.

// The join's constants as l2d.py has them.
const (
	joinMargin = settle
	joinMax    = 30.0
	joinCap    = gateMax + 2*joinMax
)

type plainPort struct {
	name        string
	early       []float64 // carrier up while the hold should keep it dark
	first, bpdu float64   // first carrier after l2d's first pass; mstpd's first BPDU on it
}

var (
	plainLine   = regexp.MustCompile(`(?m)^PLAIN (\S+) early=(\S+) first=(\S+) bpdu=(\S+) `)
	joinRelease = regexp.MustCompile(`(?m)^LOG (?:WARNING )?(\S+) join: (\d+) plain ports held (\S+) s, released \((.*)\): (\d+) back up(.*)$`)
	joinTake    = regexp.MustCompile(`(?m)^LOG (\S+) join: (\d+) plain ports down in the chip until spanning tree speaks on them \((\d+) had link already`)
)

func plainPorts(t *testing.T, out string) []plainPort {
	t.Helper()
	var ps []plainPort
	for _, m := range plainLine.FindAllStringSubmatch(out, -1) {
		p := plainPort{name: m[1], first: gateNum(m[3]), bpdu: gateNum(m[4])}
		if m[2] != "-" {
			for _, v := range strings.Split(m[2], ",") {
				f, _ := strconv.ParseFloat(v, 64)
				p.early = append(p.early, f)
			}
		}
		ps = append(ps, p)
	}
	if len(ps) == 0 {
		t.Fatalf("no plain ports in the run:\n%s", out)
	}
	return ps
}

type joinEnd struct {
	at, held   float64
	n, back    int
	why, extra string
}

func joinReleased(t *testing.T, out string) joinEnd {
	t.Helper()
	m := joinRelease.FindAllStringSubmatch(out, -1)
	if len(m) == 0 {
		t.Fatalf("the hold was never released:\n%s", out)
	}
	l := m[len(m)-1]
	at, _ := strconv.ParseFloat(l[1], 64)
	held, _ := strconv.ParseFloat(l[3], 64)
	n, _ := strconv.Atoi(l[2])
	back, _ := strconv.Atoi(l[5])
	return joinEnd{at, held, n, back, l[4], l[6]}
}

// joinFaults: what the join promises, broken. No plain port has carrier
// between l2d's first pass and mstpd's start; each links once mstpd runs
// and hears mstpd's first BPDU within a second of its carrier; no aggregate
// member is taken down; nothing is left held (the marker gone).
func joinFaults(r gateRun, ps []plainPort) []string {
	var f []string
	for _, p := range ps {
		if len(p.early) > 0 {
			f = append(f, fmt.Sprintf("%s had carrier at %v, while the hold should keep it dark", p.name, p.early))
		}
		if p.first < 0 {
			f = append(f, fmt.Sprintf("%s never linked", p.name))
			continue
		}
		if p.first < r.addbridge {
			f = append(f, fmt.Sprintf("%s linked at %.2f s, before mstpd took Bridge at %.2f s", p.name, p.first, r.addbridge))
		}
		if p.bpdu < 0 || p.bpdu-p.first > 1.0 {
			f = append(f, fmt.Sprintf("%s linked at %.2f s and heard mstpd's first BPDU at %.2f s", p.name, p.first, p.bpdu))
		}
	}
	if strings.Contains(r.out, "MEMBERDOWN ") {
		f = append(f, "an aggregate member was taken down")
	}
	if !strings.Contains(r.out, "MARKER none") {
		f = append(f, "the join's marker outlived the run")
	}
	return f
}

func TestL2dJoinConstants(t *testing.T) {
	src, err := os.ReadFile("l2d.py")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []string{"JOIN_MARGIN = SETTLE ", fmt.Sprintf("JOIN_MAX = %.1f\n", joinMax), "JOIN_CAP = GATE_MAX + 2 * JOIN_MAX\n"} {
		if !strings.Contains(string(src), c) {
			t.Errorf("l2d.py has no %q: the checks below assume it", c)
		}
	}
}

// The boot: the hold at l2d's first pass, 33 plain ports (none linked yet:
// the first plain link at that boot came 2 s after l2d's start), kept down
// through portmgrd's copy of CONFIG_DB's admin state; the aggregates'
// members up; released 6 s after the last aggregate first forwarded in the
// chip; every plain port then links with mstpd running and hears a BPDU at
// its link-up. The gate's own promises still hold.
func TestL2dJoinHoldsPlainPortsUntilTheAggregatesSettle(t *testing.T) {
	out := runL2dGate(t, "boot")
	r := parseGate(t, out)
	if f := gateFaults(r); len(f) > 0 {
		t.Errorf("the gate: %s\n%s", strings.Join(f, "\n"), out)
	}
	ps := plainPorts(t, out)
	if f := joinFaults(r, ps); len(f) > 0 {
		t.Errorf("%s\n%s", strings.Join(f, "\n"), out)
	}
	m := joinTake.FindStringSubmatch(out)
	if m == nil || m[2] != "33" || m[3] != "0" {
		t.Errorf("want the hold of 33 plain ports, none linked, at l2d's first pass:\n%s", out)
	}
	if !strings.Contains(out, "join: admin_status set up again (") {
		t.Errorf("portmgrd's copy was not undone (the model's portmgrd wrote nothing?):\n%s", out)
	}
	e := joinReleased(t, out)
	if !strings.HasPrefix(e.why, "every linked aggregate settled (PortChannel_lag1, PortChannel_lag2)") || e.back != 33 {
		t.Errorf("released %q, %d back up; want both aggregates settled, 33 back:\n%s", e.why, e.back, out)
	}
	var last float64
	for _, a := range regexp.MustCompile(`(?m)^LOG (\S+) join: PortChannel_\S+ forwarding`).FindAllStringSubmatch(out, -1) {
		v, _ := strconv.ParseFloat(a[1], 64)
		last = max(last, v)
	}
	if last == 0 || e.at < last+joinMargin-slack || e.at > last+joinMargin+0.5 {
		t.Errorf("released at %.2f s, the last aggregate settled at %.2f s: want %.0f s after\n%s", e.at, last, joinMargin, out)
	}
	if e.at > r.addbridge+joinMax+slack {
		t.Errorf("released at %.2f s, after the deadline (mstpd at %.2f s)", e.at, r.addbridge)
	}
}

// Mutation: without the hold the plain ports link during the gate, silent
// for 7 to 23 s until mstpd starts: what threw the far end of the plain leg
// into a re-sync.
func TestL2dJoinMutationFails(t *testing.T) {
	out := runL2dGate(t, "boot-nojoin")
	r := parseGate(t, out)
	if len(joinFaults(r, plainPorts(t, out))) == 0 {
		t.Errorf("the run without the hold passes the join's checks; they test nothing:\n%s", out)
	}
}

// No aggregate links (teamd never selects a member): the gate completes on
// the rest, and the hold ends as mstpd starts.
func TestL2dJoinNoAggregateReleasesAtOnce(t *testing.T) {
	out := runL2dGate(t, "noagg")
	r := parseGate(t, out)
	if f := joinFaults(r, plainPorts(t, out)); len(f) > 0 {
		t.Errorf("%s\n%s", strings.Join(f, "\n"), out)
	}
	e := joinReleased(t, out)
	if e.why != "no aggregate has link" || e.at > r.addbridge+0.3 {
		t.Errorf("released at %.2f s (%s), mstpd at %.2f s: want at once\n%s", e.at, e.why, r.addbridge, out)
	}
}

// One aggregate's members never enabled in the chip: the gate starts mstpd
// at GATE_MAX, that aggregate never forwards, and the hold ends JOIN_MAX
// after mstpd started, naming it.
func TestL2dJoinDeadline(t *testing.T) {
	out := runL2dGate(t, "deadline")
	r := parseGate(t, out)
	if f := joinFaults(r, plainPorts(t, out)); len(f) > 0 {
		t.Errorf("%s\n%s", strings.Join(f, "\n"), out)
	}
	e := joinReleased(t, out)
	if !strings.Contains(e.why, "s after mstpd started, not settled: PortChannel_lag2") {
		t.Errorf("released %q; want the deadline naming the aggregate\n%s", e.why, out)
	}
	if e.at < r.addbridge+joinMax-slack || e.at > r.addbridge+joinMax+0.5 {
		t.Errorf("released at %.2f s, mstpd at %.2f s: want %.0f s after\n%s", e.at, r.addbridge, joinMax, out)
	}
	if e.held >= joinCap {
		t.Errorf("held %.1f s: the cap, not the deadline, ended it", e.held)
	}
}

// l2d killed (nothing undone) and started again, in the gate and after
// mstpd started: the new l2d reads the marker, keeps the ports down and
// releases them by the same rule (counted from mstpd's start as the marker
// recorded it, where it adopts mstpd).
func TestL2dJoinSurvivesAnL2dRestart(t *testing.T) {
	for sc, want := range map[string]string{
		"kill-gate":    "join: the hold of 33 ports kept, taken 10.0 s ago: spanning tree starts again",
		"kill-started": "join: the hold of 33 ports kept (taken ",
	} {
		out := runL2dGate(t, sc)
		r := parseGate(t, out)
		if f := joinFaults(r, plainPorts(t, out)); len(f) > 0 {
			t.Errorf("%s: %s\n%s", sc, strings.Join(f, "\n"), out)
		}
		if !strings.Contains(out, want) {
			t.Errorf("%s: no %q\n%s", sc, want, out)
		}
		if e := joinReleased(t, out); !strings.HasPrefix(e.why, "every linked aggregate settled") || e.back != 33 {
			t.Errorf("%s: released %q, %d back", sc, e.why, e.back)
		}
		if n := len(joinTake.FindAllString(out, -1)); n != 1 {
			t.Errorf("%s: the hold taken %d times, want once (the second l2d keeps it)", sc, n)
		}
	}
}

// A BPDU guard hold and a leave under way each keep their port down when
// the join lets the others go.
func TestL2dJoinLeavesOtherHolds(t *testing.T) {
	for _, sc := range []string{"bpduguard", "leave"} {
		out := runL2dGate(t, sc)
		e := joinReleased(t, out)
		if e.back != 32 || !strings.Contains(e.extra, "held down still: Ethernet_p15") {
			t.Errorf("%s: %d back up (%s); want Ethernet_p15 kept down\n%s", sc, e.back, e.extra, out)
		}
		for _, p := range plainPorts(t, out) {
			if p.name == "Ethernet_p15" && p.first >= 0 {
				t.Errorf("%s: the held port linked at %.2f s", sc, p.first)
			}
		}
	}
}

// swss restarts: a new Bridge, the gate again, and the hold again.
func TestL2dJoinAfterASwssRestart(t *testing.T) {
	out := runL2dGate(t, "swss")
	r := parseGate(t, out)
	if f := joinFaults(r, plainPorts(t, out)); len(f) > 0 {
		t.Errorf("%s\n%s", strings.Join(f, "\n"), out)
	}
	if n := len(joinTake.FindAllString(out, -1)); n != 2 {
		t.Errorf("the hold taken %d times, want at the boot and at the restart:\n%s", n, out)
	}
	if e := joinReleased(t, out); e.at < 100 {
		t.Errorf("the restart's hold released at %.2f s", e.at)
	}
}

// Nothing held where the gate does not run: an l2d restarted with mstpd
// holding Bridge, and loop protection without spanning tree.
func TestL2dJoinNotWithoutTheGate(t *testing.T) {
	out := runL2dGate(t, "adopt")
	if !strings.Contains(out, "ADOPT-PORTWRITES 0") {
		t.Errorf("the adopted start wrote a port's admin state:\n%s", out)
	}
	tail := out[strings.Index(out, "ADOPT "):]
	if strings.Contains(tail, " join: ") {
		t.Errorf("the adopted start logged the join:\n%s", tail)
	}
	out = runL2dGate(t, "lpo")
	if strings.Contains(out, " join: ") || strings.Contains(out, "MEMBERDOWN") {
		t.Errorf("loop protection alone took the hold:\n%s", out)
	}
	for _, p := range plainPorts(t, out) {
		if p.first < 0 {
			t.Errorf("loop protection alone: %s never linked", p.name)
		}
	}
}

// orchagent takes the ports' admin writes 40 s late (busy, as at the
// DX010's boots): the plain ports link before the hold reaches the chip.
// The gate then waits for every held port to read admin down in ASIC_DB, so
// mstpd starts with them dark, and each one's next link hears mstpd at its
// link-up. Mutation: a gate that does not wait starts mstpd while they are
// linked and silent.
func TestL2dJoinGateWaitsForTheHoldInTheChip(t *testing.T) {
	check := func(sc string) []string {
		out := runL2dGate(t, sc)
		r := parseGate(t, out)
		var f []string
		for _, m := range regexp.MustCompile(`(?m)^PLAIN (\S+) early=\S+ first=\S+ bpdu=(\S+) attook=(\S+) after=(\S+)$`).FindAllStringSubmatch(out, -1) {
			if m[3] != "down" {
				f = append(f, fmt.Sprintf("%s linked when mstpd took Bridge at %.2f s", m[1], r.addbridge))
			}
			if after, bpdu := gateNum(m[4]), gateNum(m[2]); after < 0 || bpdu < 0 || bpdu-after > 1.0 {
				f = append(f, fmt.Sprintf("%s: carrier after mstpd's start at %s, first BPDU at %s", m[1], m[4], m[2]))
			}
		}
		if !strings.Contains(out, "MARKER none") {
			f = append(f, "the marker outlived the run")
		}
		if sc == "slowport" && !strings.Contains(out, "still waiting for the chip after 30 s: the join's ports not yet down in the chip: ") {
			f = append(f, "the gate's wait does not name the held ports")
		}
		return f
	}
	if f := check("slowport"); len(f) > 0 {
		t.Errorf("%s", strings.Join(f, "\n"))
	}
	if f := check("slowport-nowait"); len(f) == 0 {
		t.Errorf("a gate that does not wait for the hold passes; the check tests nothing")
	}
}

// A swss restart as the lab VS ran it: the leave first, the far ends still
// there, the new orchagent bringing the ports up from CONFIG_DB at once, and
// vlanmgrd's new Bridge 4 s after APPL_DB's PortInitDone. The join taken
// when the leave ends holds the plain ports into the new gate. Mutation: a
// hold released by the rule while mstpd still held the old Bridge (the
// lab's first run: "no aggregate has link", the plain ports up and silent
// for 4 s until the gate) fails.
func TestL2dJoinAcrossASwssRestartsLeave(t *testing.T) {
	out := runL2dGate(t, "swss-leave")
	r := parseGate(t, out)
	if f := joinFaults(r, plainPorts(t, out)); len(f) > 0 {
		t.Errorf("%s\n%s", strings.Join(f, "\n"), out)
	}
	if !strings.Contains(out, "leave over (syncd started again since the leave (stop)): 0 ports back") {
		t.Errorf("the leave's end brought ports up instead of leaving them to the join:\n%s", out)
	}
	out = runL2dGate(t, "swss-leave-old")
	r = parseGate(t, out)
	if len(joinFaults(r, plainPorts(t, out))) == 0 {
		t.Errorf("the hold released before the gate passes; the check tests nothing:\n%s", out)
	}
}
