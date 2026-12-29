package apcpdu

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The loop holds the first push of a run while it would switch an outlet; it
// asks the driver which ones.
func TestPlanOutletsNamesWhatAPushWouldSwitch(t *testing.T) {
	c, _ := newTestCollector(t)
	snap, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var desired []devicemodel.OutletDesired
	for _, o := range snap.Outlets {
		desired = append(desired, devicemodel.OutletDesired{Index: o.Index, On: o.On})
	}
	if got := c.PlanOutlets(desired); len(got) != 0 {
		t.Errorf("a push equal to the card plans %v", got)
	}
	desired[2].On = !desired[2].On
	desired = append(desired, devicemodel.OutletDesired{Index: 99, On: true})
	if got := c.PlanOutlets(desired); len(got) != 1 || got[0] != desired[2].Index {
		t.Errorf("PlanOutlets = %v, want [%d]", got, desired[2].Index)
	}
}

// A card that does not answer gets a power cycle once: it may have done it,
// and a repeat would cut the load again. An on or off is repeated.
func TestAPowerCycleIsSentOnce(t *testing.T) {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	count := func() int {
		n := 0
		buf := make([]byte, 1500)
		_ = pc.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		for {
			if _, _, err := pc.ReadFrom(buf); err != nil {
				return n
			}
			n++
		}
	}
	s := &SNMP{Host: "127.0.0.1", WriteCommunity: "private", Retries: 2, Timeout: 50 * time.Millisecond, port: uint16(pc.LocalAddr().(*net.UDPAddr).Port)}
	if err := s.SetInt(context.Background(), oidOutletCtlCmd+".3", outletCmdReboot); err == nil {
		t.Error("an unanswered power cycle was reported as done")
	}
	if n := count(); n != 1 {
		t.Errorf("the power cycle was sent %d times", n)
	}
	_ = s.SetInt(context.Background(), oidOutletCtlCmd+".3", outletCmdOn)
	if n := count(); n < 2 {
		t.Errorf("an unanswered \"on\" was sent %d times, want a retry", n)
	}
}
