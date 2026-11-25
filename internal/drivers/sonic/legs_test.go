package sonic

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// A breakout cable's legs on the DX010 (legs.go, docs/drivers/breakout.md
// 16.16), against the switch as it was read on 2026-11-24 17:20 MST
// (collect-cage20-legs.txt): cages 3, 20 and 22 split 4x25G, no lane of them
// linked, the lane switches attached in the bridge. Live at 16:48:53 that
// day the cable's leg printed 1, plugged into cage 20, linked as Ethernet79
// (lane 112), the cage's fourth child port: on this board cage 20's legs run
// opposite SONiC's order.
const fixtureCage20Legs = "../../../docs/fixtures/sonic-igmp-202511.20261116-6c8eb1cf7/collect-cage20-legs.txt"

func legRig(t *testing.T, cages ...int) *controlRig {
	t.Helper()
	r := rig20261106(t, fixtureCage20Legs)
	for _, cage := range cages {
		if err := r.c.AttachLaneSwitch(cage, devicemodel.Attachment{MAC: laneMAC, Name: "lane-switch"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r
}

func laneNames(t *testing.T, r *controlRig, cage int) (names, aliases []string) {
	t.Helper()
	v, err := r.c.Lanes(cage)
	if err != nil {
		t.Fatal(err)
	}
	for i, l := range v.Lanes {
		if l.Index != i+1 || !reflect.DeepEqual(l.Interfaces, []string{l.IfName}) {
			t.Errorf("cage %d lane %d: index %d interfaces %v", cage, i+1, l.Index, l.Interfaces)
		}
		names = append(names, l.IfName)
	}
	return names, v.LaneAliases
}

// Port N of cage 20's lane switch is leg N: Ethernet79 first, labelled by
// the leg (Eth20/1), whatever SONiC's alias for Ethernet79 is (Eth20/4).
// Cages 3 and 22 keep SONiC's order: no leg of theirs has been seen.
func TestLegOrderPerCage(t *testing.T) {
	r := legRig(t, 3, 20, 22)
	for _, tc := range []struct {
		cage    int
		names   []string
		aliases []string
	}{
		{20, []string{"Ethernet79", "Ethernet78", "Ethernet77", "Ethernet76"}, []string{"Eth20/1", "Eth20/2", "Eth20/3", "Eth20/4"}},
		{3, []string{"Ethernet8", "Ethernet9", "Ethernet10", "Ethernet11"}, []string{"Eth3/1", "Eth3/2", "Eth3/3", "Eth3/4"}},
		{22, []string{"Ethernet84", "Ethernet85", "Ethernet86", "Ethernet87"}, []string{"Eth22/1", "Eth22/2", "Eth22/3", "Eth22/4"}},
	} {
		names, aliases := laneNames(t, r, tc.cage)
		if !reflect.DeepEqual(names, tc.names) || !reflect.DeepEqual(aliases, tc.aliases) {
			t.Errorf("cage %d: lanes %v aliases %v, want %v %v", tc.cage, names, aliases, tc.names, tc.aliases)
		}
	}
	// SONiC's own alias is left as it is: the capture's Ethernet79 is Eth20/4.
	if !strings.Contains(r.fr.Fixture, `"PORT|Ethernet79": {"admin_status": "up", "alias": "Eth20/4"`) {
		t.Errorf("the capture's alias of Ethernet79 is not Eth20/4")
	}
	// The cage itself is still read from its first SONiC port.
	snap, _ := r.c.Collect(context.Background())
	if p := port(snap, 20); p.IfName != "Ethernet76" || p.Lanes != 4 {
		t.Errorf("cage 20: %s, %d lanes", p.IfName, p.Lanes)
	}
}

func legBase(t *testing.T, r *controlRig, cage int) []devicemodel.PortDesired {
	t.Helper()
	v, err := r.c.Lanes(cage)
	if err != nil {
		t.Fatal(err)
	}
	var ds []devicemodel.PortDesired
	for _, l := range v.Lanes {
		ds = append(ds, devicemodel.PortDesired{Index: l.Index, Enabled: l.Enabled, VLANSet: true, NativeVLAN: 1})
	}
	return ds
}

func applyCage(t *testing.T, r *controlRig, cage int, name string, ds []devicemodel.PortDesired) []string {
	t.Helper()
	n := len(r.fr.Commands)
	if _, err := r.c.ApplyLanes(context.Background(), cage, ds); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	got := append([]string(nil), r.fr.Commands[n:]...)
	if _, err := r.c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	n = len(r.fr.Commands)
	if k, err := r.c.ApplyLanes(context.Background(), cage, ds); err != nil || k != 0 {
		t.Errorf("%s: a second apply wrote %q (%d, %v)", name, r.fr.Commands[n:], k, err)
	}
	return got
}

// A write to the lane switch's port 1 lands on the leg printed 1's SONiC
// port, and so does every per-lane write: state, name, speed, FEC.
func TestPortOneIsLegOne(t *testing.T) {
	r := legRig(t, 20)
	base := legBase(t, r, 20)
	if got := applyCage(t, r, 20, "as it is", base); len(got) != 0 {
		t.Fatalf("the capture as it is needs no write: %q", got)
	}
	ds := edit(base, 1, func(d *devicemodel.PortDesired) {
		d.Enabled = false
		d.Description = "leg-one"
		d.SpeedMbps = 10000
	})
	off := devicemodel.FECDisabled
	ds = edit(ds, 4, func(d *devicemodel.PortDesired) { d.FEC = &off })
	got := applyCage(t, r, 20, "port 1 and port 4", ds)
	// The 10G speed takes the module rule's FEC with it (none at 10G), on
	// the same SONiC port; the batch's switch-wide tail follows the save.
	want := []string{
		"sudo config interface speed Ethernet79 10000",
		"sudo config interface shutdown Ethernet79",
		"sudo sonic-db-cli CONFIG_DB hset 'PORT|Ethernet79' description 'leg-one'",
		"sudo config interface fec Ethernet79 none",
		"sudo config interface fec Ethernet76 none",
		save,
	}
	if len(got) < len(want) || !reflect.DeepEqual(got[:len(want)], want) {
		t.Errorf("commands\n  got  %q\n  want %q", got, want)
	}
	for _, c := range got {
		if strings.Contains(c, "Ethernet77") || strings.Contains(c, "Ethernet78") {
			t.Errorf("a write to a leg the push did not change: %q", c)
		}
	}
	v, _ := r.c.Lanes(20)
	if l := v.Lanes[0]; l.IfName != "Ethernet79" || l.Enabled || l.Description != "leg-one" {
		t.Errorf("port 1 read back: %s enabled %v %q", l.IfName, l.Enabled, l.Description)
	}
}

// An aggregate of the lane switch's ports 1 and 2 is legs 1 and 2:
// PortChannel2001 of Ethernet79 and Ethernet78, read back as ports 1 and 2.
func TestLegAggregate(t *testing.T) {
	r := legRig(t, 20)
	ds := legBase(t, r, 20)
	ds[0].LAG, ds[1].LAG = 1, 1
	got := applyCage(t, r, 20, "aggregate of ports 1-2", ds)
	joined := strings.Join(got, "\n")
	for _, ln := range []string{"Ethernet79", "Ethernet78"} {
		if !strings.Contains(joined, "sudo config portchannel member add PortChannel2001 "+ln) {
			t.Errorf("%s did not join PortChannel2001: %q", ln, got)
		}
	}
	for _, ln := range []string{"Ethernet76", "Ethernet77"} {
		if strings.Contains(joined, "member add PortChannel2001 "+ln) {
			t.Errorf("%s joined: %q", ln, got)
		}
	}
	v, _ := r.c.Lanes(20)
	for _, l := range v.Lanes {
		if want := map[bool]int{true: 1}[l.Index <= 2]; l.LAGID != want {
			t.Errorf("port %d (%s): LAGID %d", l.Index, l.IfName, l.LAGID)
		}
	}
}

// A re-split to 2x50G keeps the order: the 50G leg 1 is module lanes 1-2,
// which on cage 20 are SONiC's second child (Ethernet78, lanes 111,112).
func TestLegOrderAfterAResplit(t *testing.T) {
	r := legRig(t, 20)
	ds := legBase(t, r, 20)
	for i := range ds {
		ds[i].SpeedMbps = 50000
	}
	if _, err := r.c.ApplyLanes(context.Background(), 20, ds); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(r.fr.Commands, "\n"), "config interface breakout -f -y Ethernet76 '2x50G'") {
		t.Fatalf("no re-split: %q", r.fr.Commands)
	}
	if _, err := r.c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	names, aliases := laneNames(t, r, 20)
	if !reflect.DeepEqual(names, []string{"Ethernet78", "Ethernet76"}) || !reflect.DeepEqual(aliases, []string{"Eth20/1", "Eth20/2"}) {
		t.Errorf("2x50G: lanes %v aliases %v", names, aliases)
	}
}

// legOrder on its own: a whole cage, an unknown platform, a listed cage.
func TestLegOrderTable(t *testing.T) {
	four := []string{"Ethernet76", "Ethernet77", "Ethernet78", "Ethernet79"}
	if got := legOrder("x86_64-cel_seastone-r0", 20, four); !reflect.DeepEqual(got, []string{"Ethernet79", "Ethernet78", "Ethernet77", "Ethernet76"}) {
		t.Errorf("cage 20: %v", got)
	}
	if got := legOrder("x86_64-cel_seastone-r0", 20, four[:1]); !reflect.DeepEqual(got, four[:1]) {
		t.Errorf("whole cage: %v", got)
	}
	if got := legOrder("x86_64-kvm_x86_64-r0", 20, four); !reflect.DeepEqual(got, four) {
		t.Errorf("another platform: %v", got)
	}
	if !reflect.DeepEqual(four, []string{"Ethernet76", "Ethernet77", "Ethernet78", "Ethernet79"}) {
		t.Errorf("legOrder changed its argument: %v", four)
	}
}
