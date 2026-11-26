package sonic

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// A VLAN orchagent makes sits in the switch's default STP instance, which
// forwards on every port, until disunified-l2d has moved it into its own
// (docs/drivers/sonic.md §11.44). On the DX010's 202511 capture, where l2d
// runs RSTP, a VLAN the push makes gets its first member only after the
// batch has waited for that: l2d asked to look now, then the chip's
// mapping read from ASIC_DB. A VLAN already in its own instance needs no
// wait, and without l2d's spanning tree nothing waits.
func TestNewVLANMembersWaitForTheirSTPInstance(t *testing.T) {
	r := rig202511(t, nil)
	if !r.fr.l2dSTP() {
		t.Fatal("capture changed: disunified-l2d does not run spanning tree in it")
	}
	ctx := context.Background()
	if _, err := r.c.EnsureVLANs(ctx, []int{1, 2, 5}); err != nil {
		t.Fatal(err)
	}
	base := r.baseline()
	r.expect("a member of the new Vlan5", edit(base, 3, func(d *devicemodel.PortDesired) { d.TaggedVLANs = []int{5} }),
		append(STPMapWaitLines(5), "sudo config vlan member add 5 Ethernet8", save))
	if len(r.fr.UnmappedJoins) > 0 {
		t.Errorf("members added while their VLAN was in the default STP instance: %v", r.fr.UnmappedJoins)
	}

	// Vlan2 was in its own instance when the switch was read: no wait.
	tagged := edit(base, 3, func(d *devicemodel.PortDesired) { d.TaggedVLANs = []int{5} })
	r.expect("a member of Vlan2", edit(tagged, 4, func(d *devicemodel.PortDesired) { d.TaggedVLANs = []int{2} }),
		[]string{"sudo config vlan member add 2 Ethernet12", save})
}

// l2d does not map the new VLAN (it is not running): the batch stops at
// the wait, before any member is added, and the apply fails -- retried
// on the next cycle, when it goes through once l2d maps the VLAN.
func TestNoMemberJoinsAnUnmappedVLAN(t *testing.T) {
	r := rig202511(t, nil)
	ctx := context.Background()
	if _, err := r.c.EnsureVLANs(ctx, []int{1, 2, 6}); err != nil {
		t.Fatal(err)
	}
	r.fr.L2dMapsNothing = true
	ds := edit(r.baseline(), 3, func(d *devicemodel.PortDesired) { d.TaggedVLANs = []int{6} })
	n := len(r.fr.Commands)
	if _, err := r.c.ApplyPorts(ctx, ds); err == nil || !strings.Contains(err.Error(), "Vlan6 not in a spanning-tree instance of its own") {
		t.Fatalf("ApplyPorts: %v, want the wait's refusal", err)
	}
	if got, want := r.fr.Commands[n:], STPMapWaitLines(6); !reflect.DeepEqual(got, want) {
		t.Errorf("the batch ran past the wait:\n  got  %q\n  want %q", got, want)
	}
	if _, ok := r.fr.table("cfg_vlan_member")["VLAN_MEMBER|Vlan6|Ethernet8"]; ok || len(r.fr.UnmappedJoins) > 0 {
		t.Errorf("a member joined Vlan6 in the default STP instance: %v", r.fr.UnmappedJoins)
	}
	r.fr.L2dMapsNothing = false
	if _, err := r.c.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	r.expect("the next cycle", ds, append(STPMapWaitLines(6), "sudo config vlan member add 6 Ethernet8", save))
}

// Spanning tree off in l2d's config (the controller's STP off): every VLAN
// forwards on every port anyway, and nothing waits.
func TestNoSTPWaitWithSpanningTreeOff(t *testing.T) {
	r := rig202511(t, func(fr *FixtureRunner) {
		in := fr.l2Inst()
		in.Conf.STP.Enabled = false
		fr.setL2Inst(in)
	})
	if _, err := r.c.EnsureVLANs(context.Background(), []int{1, 2, 5}); err != nil {
		t.Fatal(err)
	}
	r.expect("STP off", edit(r.baseline(), 3, func(d *devicemodel.PortDesired) { d.TaggedVLANs = []int{5} }),
		[]string{"sudo config vlan member add 5 Ethernet8", save})
}
