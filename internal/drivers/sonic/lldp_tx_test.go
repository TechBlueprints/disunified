package sonic

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The DX010 as read on 2026-11-28 (collect-lldp-rx-only.txt): cage 20 split
// 4x25G with its four lanes linked, every interface lldpd manages at
// rx-and-tx but Ethernet20 (the empty cage 6), set rx-only by hand for the
// capture so the read of that status is the switch's own.
const fixtureLLDPRxOnly = "../../../docs/fixtures/sonic-igmp-202511.20261116-6c8eb1cf7/collect-lldp-rx-only.txt"

func lldpWrites(cmds []string) []string {
	var out []string
	for _, c := range cmds {
		if strings.Contains(c, " lldp status ") {
			out = append(out, c)
		}
	}
	return out
}

// An owned cage's lanes only receive, so a switch cabled to a lane never
// reports this switch on that port (docs/drivers/breakout.md 16.19); a lane
// handed back sends again, and so does every other interface.
func TestOwnedLanesSendNoLLDP(t *testing.T) {
	r := rig20261106(t, fixtureLLDPRxOnly)
	base := r.baseline()
	status := func(iface, s string) string { return "sudo " + lldpStatusSet(iface, s) }
	settle := func(name string) {
		t.Helper()
		r.collect()
		if got, _ := r.apply(base); len(lldpWrites(got)) != 0 {
			t.Errorf("%s: the next apply wrote %q", name, lldpWrites(got))
		}
	}

	// No lane switch: the hand-set port goes back to lldpd's default, and
	// nothing else of lldpd's is written.
	got, _ := r.apply(base)
	if w := lldpWrites(got); !reflect.DeepEqual(w, []string{status("Ethernet20", "rx-and-tx")}) {
		t.Errorf("no lane switch: %q", w)
	}
	settle("no lane switch")

	// A lane switch on cage 20: its four lanes go receive-only, and the
	// first-push hold never sees it. The apply counts the cage, as it counts
	// the driver's other own writes (runPlan: the module's FEC).
	if err := r.c.AttachLaneSwitch(20, devicemodel.Attachment{MAC: laneMAC, Name: "lane-switch"}); err != nil {
		t.Fatal(err)
	}
	r.collect()
	if planned := r.c.PlanPorts(base); len(planned) != 0 {
		t.Errorf("attached: PlanPorts %v, want none (the lanes' status is not a controller setting)", planned)
	}
	got, n := r.apply(base)
	want := []string{status("Ethernet76", "rx-only"), status("Ethernet77", "rx-only"), status("Ethernet78", "rx-only"), status("Ethernet79", "rx-only")}
	if w := lldpWrites(got); !reflect.DeepEqual(w, want) || n != 1 || len(got) != len(want)+1 {
		t.Errorf("attached: %q (%d ports), want %q (1); all: %q", w, n, want, got)
	}
	settle("attached")

	// Detached: the lanes are the device's again and send.
	r.c.DetachLaneSwitch(20)
	r.collect()
	got, _ = r.apply(base)
	want = []string{status("Ethernet76", "rx-and-tx"), status("Ethernet77", "rx-and-tx"), status("Ethernet78", "rx-and-tx"), status("Ethernet79", "rx-and-tx")}
	if w := lldpWrites(got); !reflect.DeepEqual(w, want) {
		t.Errorf("detached: %q, want %q", w, want)
	}
	settle("detached")
}

// lldpd forgets the setting on an lldp container restart; the read shows
// it, and the next reconcile writes it again.
func TestOwnedLanesLLDPAfterLLDPRestart(t *testing.T) {
	r := rig20261106(t, fixtureLLDPRxOnly)
	base := r.baseline()
	if err := r.c.AttachLaneSwitch(20, devicemodel.Attachment{MAC: laneMAC, Name: "lane-switch"}); err != nil {
		t.Fatal(err)
	}
	r.collect()
	r.apply(base)
	r.collect()
	// The container restarted: every interface back at the default.
	sec := sections(r.fr.Fixture)["lldp_status"]
	r.fr.UseSection("lldp_status", strings.ReplaceAll(sec, "rx-only", "rx-and-tx"))
	r.collect()
	got, _ := r.apply(base)
	if w := lldpWrites(got); len(w) != 4 || !strings.Contains(w[0], "Ethernet76 lldp status rx-only") {
		t.Errorf("after the restart: %q", w)
	}
}

// A capture without the section (before 2026-11-28) writes nothing.
func TestLLDPStatusUnreadWritesNothing(t *testing.T) {
	r := rig20261106(t, fixtureCage20Legs)
	if err := r.c.AttachLaneSwitch(20, devicemodel.Attachment{MAC: laneMAC, Name: "lane-switch"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.apply(r.baseline()); len(lldpWrites(got)) != 0 {
		t.Errorf("no lldp_status read: wrote %q", lldpWrites(got))
	}
}
