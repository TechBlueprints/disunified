package sonic

import (
	"context"
	"reflect"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// A breakout cable's leg N is SONiC's child N on the DX010's cage 20
// (docs/drivers/breakout.md 16.16): live 2026-11-25 18:32:41 MST the leg
// printed 1, read at the far end's port, linked as Ethernet76 (lane 109,
// Eth20/1). The capture is the switch as read on 2026-11-24 17:20 MST
// (collect-cage20-legs.txt): cages 3, 20 and 22 split 4x25G, no lane linked.
const fixtureCage20Legs = "../../../docs/fixtures/sonic-igmp-202511.20261116-6c8eb1cf7/collect-cage20-legs.txt"

func TestCage20LegsInSONiCOrder(t *testing.T) {
	r := rig20261106(t, fixtureCage20Legs)
	if err := r.c.AttachLaneSwitch(20, devicemodel.Attachment{MAC: laneMAC, Name: "lane-switch"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	v, err := r.c.Lanes(20)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for i, l := range v.Lanes {
		if l.Index != i+1 {
			t.Errorf("lane %d: index %d", i+1, l.Index)
		}
		names = append(names, l.IfName)
	}
	if want := []string{"Ethernet76", "Ethernet77", "Ethernet78", "Ethernet79"}; !reflect.DeepEqual(names, want) || !reflect.DeepEqual(v.LaneAliases, []string{"Eth20/1", "Eth20/2", "Eth20/3", "Eth20/4"}) {
		t.Errorf("cage 20: lanes %v aliases %v, want %v", names, v.LaneAliases, want)
	}
	// A write to the lane switch's port 1 is leg 1's port.
	var ds []devicemodel.PortDesired
	for _, l := range v.Lanes {
		ds = append(ds, devicemodel.PortDesired{Index: l.Index, Enabled: l.Index != 1, VLANSet: true, NativeVLAN: 1})
	}
	n := len(r.fr.Commands)
	if _, err := r.c.ApplyLanes(context.Background(), 20, ds); err != nil {
		t.Fatal(err)
	}
	if got := r.fr.Commands[n:]; len(got) < 2 || got[0] != "sudo config interface shutdown Ethernet76" || got[1] != save {
		t.Errorf("port 1 down: %q", got)
	}
}
