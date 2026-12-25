package informloop

import (
	"context"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// describedOnce wraps a collector and reports a rewritten description on the
// second and later collects, as the Aruba driver does when LLDP corrects a
// port's description.
type describedOnce struct {
	devicemodel.Collector
	n int
}

func (d *describedOnce) Collect(ctx context.Context) (*devicemodel.Snapshot, error) {
	snap, err := d.Collector.Collect(ctx)
	if err != nil {
		return nil, err
	}
	d.n++
	if d.n > 1 {
		snap.Described = []int{27}
	}
	return snap, nil
}

// A collect that rewrote a port's description from LLDP asks for a
// provision, because the controller draws the port's name from that
// description: without it the new name would wait for an unrelated layout
// change.
func TestDescribedPortProvisions(t *testing.T) {
	r := startLayoutRun(t, guestHere, t.TempDir())
	d := &describedOnce{Collector: r.l.cfg.Collector}
	r.l.cfg.Collector = d
	var described int
	r.l.cfg.OnDescribed = func(*devicemodel.Snapshot) { described++ }

	r.cycle()
	if described != 0 {
		t.Fatalf("OnDescribed ran with no rewritten description (%d)", described)
	}
	r.cycle()
	if described != 1 {
		t.Fatalf("OnDescribed ran %d times, want once", described)
	}
	if !strings.Contains(r.log.String(), "port descriptions rewritten from LLDP on ports [27]") {
		t.Errorf("log:\n%s", r.log.String())
	}
}
