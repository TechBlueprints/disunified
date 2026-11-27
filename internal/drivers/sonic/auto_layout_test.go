package sonic

import (
	"context"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The automatic split and join (auto_layout.go, docs/drivers/breakout.md
// 16.18) against the DX010 read on 2026-11-25 at 20:40 MST
// (collect-farend.txt): cage 16 whole, holding a 100G breakout AOC ("100G
// AOC (Active Optical Cable) or 25GAUI C2M AOC") that xcvrd has not read,
// no link; cage 20 split 4x25G with its breakout DAC and a lane aggregate;
// cages 31 and 32 the uplink's straight DACs. The sfputil read
// (sfp-read-farend.txt) is presence, the EEPROM of the cages xcvrd has not
// read, and byte 113 of every whole cage's module: 0x40 on cage 16 (four
// far ends, one channel each), 0x10 on cages 31 and 32 (one far end, four
// channels), 0x00 (unspecified) on the others.

const autoDir = "../../../docs/fixtures/sonic-igmp-202511.20261116-6c8eb1cf7/"

type autoRig struct {
	*controlRig
	now time.Time
}

func newAutoRig(t *testing.T) *autoRig {
	t.Helper()
	return newAutoRigOn(t, "collect-farend.txt")
}

func newAutoRigOn(t *testing.T, capture string) *autoRig {
	t.Helper()
	fr, err := NewFixtureRunner(autoDir + capture)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(autoDir + "sfp-read-farend.txt")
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

func TestFarEndByte(t *testing.T) {
	sec := sections(readAuto(t, "sfp-read-farend.txt"))
	for port, want := range map[string]int{"Ethernet60": 4, "Ethernet120": 0, "Ethernet124": 0, "Ethernet8": 0, "Ethernet0": 0} {
		b, ok := parseFarEnd(sec["farend "+port])
		if !ok || farEndPorts(b) != want {
			t.Errorf("%s: byte 113 0x%02x (%v) asks for %d ports, want %d", port, b, ok, farEndPorts(b), want)
		}
	}
	if farEndPorts(0x50) != 2 {
		t.Errorf("2 far ends of 2 channels")
	}
}

func readAuto(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(autoDir + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Cage 16 splits to 4x25G once its module's byte 113 is read; nothing else
// does; not under a forced speed, never in the controller-only plan.
func TestBreakoutCableSplitsItsCage(t *testing.T) {
	r := newAutoRig(t)
	base := r.baseline()
	if r.c.auto.split[16] != 4 || len(r.c.auto.split) != 1 {
		t.Fatalf("due splits %v, want cage 16 to 4", r.c.auto.split)
	}
	if got := r.c.PlanPorts(base); containsInt(got, 16) {
		t.Errorf("the controller-only plan has the split: %v", got)
	}
	got, _ := r.apply(base)
	if b := breakouts(got); len(b) != 1 || !strings.Contains(b[0], "Ethernet60 '4x25G[10G]'") {
		t.Fatalf("breakouts %q, want cage 16 to 4x25G only", b)
	}
	if !strings.Contains(r.log.String(), "breakout cable with 4 far ends (SFF-8636 byte 113 = 0x40)") {
		t.Errorf("no note: %s", r.log.String())
	}
	// The module's byte is read once.
	n := len(r.fr.SfpReads)
	r.baseline()
	r.baseline()
	for _, s := range r.fr.SfpReads[n:] {
		loops := strings.Split(s, "for p in ")
		if len(loops) == 3 && strings.Contains(strings.SplitN(loops[2], ";", 2)[0], "Ethernet60") {
			t.Errorf("byte 113 read again for the same module: %s", loops[2][:60])
		}
	}
	// A forced speed on the cage is the controller's, not the cable's.
	r2 := newAutoRig(t)
	forced := edit(r2.baseline(), 16, func(d *devicemodel.PortDesired) { d.SpeedMbps = 100000 })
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
	if r.c.auto.join[20] || r.c.auto.split[20] != 0 {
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
