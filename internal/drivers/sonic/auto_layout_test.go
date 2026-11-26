package sonic

import (
	"context"
	"log"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The automatic split and join (auto_layout.go, docs/drivers/breakout.md
// 16.18) against the DX010 read on 2026-11-25 at 20:30 MST
// (collect-cage16-aoc.txt): cage 16 whole, holding a 100G AOC ("100G AOC
// (Active Optical Cable) or 25GAUI C2M AOC") that xcvrd has not read but
// whose DOM it keeps, lane 1 lit by a NIC on one leg (0.29 dBm), lanes 2-4
// dark (-19.6 to -20 dBm), no link; cage 22 split 4x25G and empty. The
// sfputil read is sfp-read-cage16-aoc.txt (presence, and cage 16's EEPROM).

const autoDir = "../../../docs/fixtures/sonic-igmp-202511.20261116-6c8eb1cf7/"

type autoRig struct {
	*controlRig
	now time.Time
}

func newAutoRig(t *testing.T) *autoRig {
	t.Helper()
	return newAutoRigOn(t, "collect-cage16-aoc.txt")
}

func newAutoRigOn(t *testing.T, capture string) *autoRig {
	t.Helper()
	fr, err := NewFixtureRunner(autoDir + capture)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(autoDir + "sfp-read-cage16-aoc.txt")
	if err != nil {
		t.Fatal(err)
	}
	fr.SfpRead = string(b)
	var buf strings.Builder
	c := NewCollector(fr)
	c.Log = log.New(&buf, "", 0)
	c.Dial = ifaceAddr(t, fr.Fixture, "Vlan4094")
	r := &autoRig{controlRig: &controlRig{t: t, c: c, fr: fr, log: &buf}, now: time.Date(2026, 11, 25, 20, 30, 0, 0, time.UTC)}
	c.clock = func() time.Time { return r.now }
	if _, err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r
}

// baseline is controlRig's, with each port's aggregate and VLANs kept (the
// switch's own uplink aggregate would otherwise be dissolved).
func (r *autoRig) baseline() []devicemodel.PortDesired {
	r.t.Helper()
	snap, err := r.c.Collect(context.Background())
	if err != nil {
		r.t.Fatal(err)
	}
	var ds []devicemodel.PortDesired
	for _, p := range snap.Ports {
		d := devicemodel.PortDesired{Index: p.Index, Enabled: p.Enabled, Description: p.Description, VLANSet: true, NativeVLAN: p.VLAN.NativeVLAN, LAG: p.LAGID}
		for _, v := range p.VLAN.Allowed {
			if v != p.VLAN.NativeVLAN {
				d.TaggedVLANs = append(d.TaggedVLANs, v)
			}
		}
		ds = append(ds, d)
	}
	return ds
}

// breakouts are the breakout commands of a batch.
func breakouts(cmds []string) []string {
	var out []string
	for _, c := range cmds {
		if strings.Contains(c, "config interface breakout") {
			out = append(out, c)
		}
	}
	return out
}

func TestCage16ReadsAsPartlyLit(t *testing.T) {
	r := newAutoRig(t)
	snap, err := r.c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p := port(snap, 16)
	if p.Optic == nil || p.Optic.MediaType != "100G AOC (Active Optical Cable) or 25GAUI C2M AOC" || p.Up || p.Lanes != 1 {
		t.Fatalf("cage 16: %+v optic %+v", p, p.Optic)
	}
	if rx := p.Optic.RxPowerLanesDBm; len(rx) != 4 || rx[0] < 0 || rx[1] > -19 || !partlyLit(rx) {
		t.Errorf("cage 16 lanes' receive power %v", rx)
	}
	if l, ok := splitLayout(p.Optic.MediaType); !ok || l.ports != 4 || l.speed != 25000 {
		t.Errorf("split layout %+v %v", l, ok)
	}
	// A straight cable with a far end lights every lane; none lit, nothing
	// to go by; a lane between lit and dark is not judged.
	for _, rx := range [][]float64{{0.3, 0.2, 0.1, 0.4}, {-20, -19.6, -20, math.Inf(-1)}, {0.3, -16, -20, -20}} {
		if partlyLit(rx) {
			t.Errorf("%v read as partly lit", rx)
		}
	}
}

// Cage 16 splits after litHold, not before; the controller-only plan (the
// first-push hold) never has it.
func TestPartlyLitCageSplitsAfterTheHold(t *testing.T) {
	r := newAutoRig(t)
	base := r.baseline()
	if got, _ := r.apply(base); len(breakouts(got)) != 0 {
		t.Fatalf("split at once: %q", breakouts(got))
	}
	r.now = r.now.Add(litHold - time.Second)
	r.baseline()
	if got, _ := r.apply(base); len(breakouts(got)) != 0 {
		t.Fatalf("split before the hold: %q", breakouts(got))
	}
	r.now = r.now.Add(2 * time.Second)
	r.baseline()
	if got := r.c.PlanPorts(base); containsInt(got, 16) {
		t.Errorf("the controller-only plan has the split: %v", got)
	}
	got, _ := r.apply(base)
	if b := breakouts(got); len(b) != 1 || !strings.Contains(b[0], "Ethernet60 '4x25G[10G]'") {
		t.Fatalf("no 4x25G split of cage 16: %q", got)
	}
	if !strings.Contains(r.log.String(), "light on some lanes only") {
		t.Errorf("no note: %s", r.log.String())
	}
	// A forced speed on the cage is the controller's, not the rule's.
	r2 := newAutoRig(t)
	forced := edit(r2.baseline(), 16, func(d *devicemodel.PortDesired) { d.SpeedMbps = 100000 })
	r2.now = r2.now.Add(litHold + time.Second)
	r2.baseline()
	if got, _ := r2.apply(forced); len(breakouts(got)) != 0 {
		t.Errorf("split over a forced 100G: %q", breakouts(got))
	}
}

// A split cage with a module is never due a join: cage 20 (its breakout
// DAC present, legs lit) through emptyHold and more.
func TestSplitCageWithAModuleStaysSplit(t *testing.T) {
	r := newAutoRig(t)
	base := r.baseline()
	r.now = r.now.Add(emptyHold + time.Minute)
	r.baseline()
	if r.c.auto.join[20] {
		t.Fatal("cage 20 due a join")
	}
	if got, _ := r.apply(base); strings.Contains(strings.Join(breakouts(got), ";"), "Ethernet76") {
		t.Errorf("cage 20 joined: %q", got)
	}
}

// The join's plan, for a cage the collector found due one: the cage's
// whole mode, the driver's own write, and a lane switch's aggregate
// dissolved first. No capture holds a split cage left empty (the one there
// was, cage 22, the controller joined before it could be read); the
// decision half is checked live at the next unplug (follow-ups.md). Here
// the collector's state marks cage 20, split with a lane switch and its
// aggregate, as due.
func TestDueJoinPlansTheWholeMode(t *testing.T) {
	r := newAutoRig(t)
	if err := r.c.AttachLaneSwitch(20, devicemodel.Attachment{MAC: laneMAC, Name: "lane-switch"}); err != nil {
		t.Fatal(err)
	}
	base := r.baseline()
	if got := r.c.PlanPorts(base); containsInt(got, 20) {
		t.Fatalf("cage 20 planned before it was due: %v", got)
	}
	r.c.mu.Lock()
	r.c.auto.join = map[int]bool{20: true}
	r.c.mu.Unlock()
	if got := r.c.PlanPorts(base); containsInt(got, 20) {
		t.Errorf("the controller-only plan has the join: %v", got)
	}
	got, _ := r.apply(base)
	joined := strings.Join(got, "\n")
	if !strings.Contains(joined, "config interface breakout -f -y Ethernet76 '1x100G[40G]'") {
		t.Fatalf("cage 20 not joined: %q", got)
	}
	if i, j := strings.Index(joined, "portchannel del PortChannel2001"), strings.Index(joined, "breakout -f -y Ethernet76"); i < 0 || i > j {
		t.Errorf("the lane switch's aggregate was not dissolved before the join: %q", got)
	}
}

// Without a presence reading nothing is joined.
func TestNoPresenceNoJoin(t *testing.T) {
	r := newAutoRig(t)
	r.fr.SfpRead = ""
	r.c.sfp.present = nil
	r.baseline()
	r.now = r.now.Add(emptyHold + time.Minute)
	r.baseline()
	if len(r.c.auto.join) != 0 {
		t.Errorf("due a join without a presence reading: %v", r.c.auto.join)
	}
}
