package sonic

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The lab VS of each release the driver runs on reads the same and takes the
// same port push (docs/drivers/sonic.md §11.51): what a new release's
// SWITCH_CAPABILITY, FEATURE and config --help add changes nothing here.
func TestEachReleaseReadsAndTakesAPush(t *testing.T) {
	caps := map[string]devicemodel.Capabilities{}
	for name, dir := range leaveDirs {
		t.Run(name, func(t *testing.T) {
			r := newL2RigAt(t, dir+leaveCollect, false, func(fr *FixtureRunner) { fr.CurrentL2d() })
			snap, err := r.c.Collect(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(snap.Ports) < 31 {
				t.Errorf("%d ports", len(snap.Ports))
			}
			if !strings.Contains(snap.System.Version, name) {
				t.Errorf("version %q does not name the release", snap.System.Version)
			}
			up := 0
			for _, p := range snap.Ports {
				if p.Up {
					up++
				}
				if p.VLAN.NativeVLAN != 1 {
					t.Errorf("port %d: native VLAN %d, want 1 (the stand-in)", p.Index, p.VLAN.NativeVLAN)
				}
			}
			if up == 0 {
				t.Error("no port reads as linked")
			}
			caps[name] = r.c.Capabilities()
			pct := 1.0

			want := func(d *devicemodel.PortDesired) {
				d.MTU = 9216
				switch d.Index {
				case 20, 21:
					d.LAG = 20
				case 22:
					d.MirrorSource, d.VLANSet = 23, false
				case 24:
					d.StormCtrl = &devicemodel.StormControlSpec{BroadcastPct: &pct}
				case 25:
					d.Enabled, d.Description = false, "spare"
				}
			}
			dev := rstp
			got, err := r.push(dev, r.ports(want))
			if err != nil {
				t.Fatalf("%v\n%s", err, r.log.String())
			}
			all := strings.Join(got, "\n")
			for _, w := range []string{"config portchannel add PortChannel20", "config mirror_session span add", "config interface storm-control", "config interface shutdown Ethernet"} {
				if !strings.Contains(all, w) {
					t.Errorf("no %q in:\n%s", w, all)
				}
			}
			if again, err := r.push(dev, r.ports(want)); err != nil || len(again) != 0 {
				t.Errorf("a second push wrote %q (%v)", again, err)
			}
		})
	}
	if a, b := caps["202511"], caps["202611"]; !reflect.DeepEqual(a, b) {
		t.Errorf("the claims differ:\n202511 %+v\n202611 %+v", a, b)
	}
}
