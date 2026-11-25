package informloop

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jamesbraid/unifi-emu/inform"

	"github.com/TechBlueprints/disunified/internal/device"
	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/TechBlueprints/disunified/internal/drivers/breakout"
	"github.com/TechBlueprints/disunified/internal/drivers/sonic"
)

// The DX010's cage 20 lane switch through the leg renumbering
// (docs/drivers/breakout.md 16.16): the build that numbers a cage's lanes by
// the cable's legs starts over the lane switch's state from before it --
// its layout.json, read off the switch on 2026-11-24, ports 1-4 =
// Ethernet76-79 -- and the controller's push it holds, the last of its
// recorded reply log (four lanes alike: untagged Default, every other VLAN
// excluded). Port N is now leg N: Ethernet79 is port 1.
//
// The stored per-port config stays with the controller's port numbers, so
// each lane whose own config differs from what the controller holds for
// its new number is withheld (a fresh port), and one that agrees is
// written as before. Here leg 4 (Ethernet76) was taken down beforehand and
// the push says port 4 enabled: it is not brought up; the other three
// match and are released.
func TestReplayLaneLegRenumbering(t *testing.T) {
	pushes := laneSwitchPushes(t, "replies-lane-switch-dx010-cage20-legs.ndjson")
	if len(pushes) == 0 {
		t.Fatal("the recording has no push")
	}
	held := pushes[len(pushes)-1]
	if !strings.Contains(held.cfg, "switch.vlan.1.port.4.mode=untagged") {
		t.Fatalf("the last push is not the seeded one")
	}

	fr, err := sonic.NewFixtureRunner(filepath.Join("..", "..", "docs", "fixtures", "sonic-igmp-202511.20261116-6c8eb1cf7", "collect-cage20-legs.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var buf syncBuf
	logger := log.New(&buf, "", 0)
	coll := sonic.NewCollector(fr)
	coll.Log = logger
	coll.L2 = false
	if _, err := coll.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	const name = "sw-cage20"
	if err := coll.AttachLaneSwitch(20, devicemodel.Attachment{MAC: laneSwitchMAC, Name: name}); err != nil {
		t.Fatal(err)
	}
	if _, err := coll.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Leg 4 down, as the old numbering's port 1 might have been: through
	// the driver itself, so the switch's state is what a write leaves.
	v, err := coll.Lanes(20)
	if err != nil {
		t.Fatal(err)
	}
	var ds []devicemodel.PortDesired
	for _, l := range v.Lanes {
		ds = append(ds, devicemodel.PortDesired{Index: l.Index, Enabled: l.Index != 4, VLANSet: true, NativeVLAN: 1})
	}
	if _, err := coll.ApplyLanes(context.Background(), 20, ds); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(fr.Recorded(), "\n"), "sudo config interface shutdown Ethernet76") {
		t.Fatalf("leg 4 was not Ethernet76: %q", fr.Recorded())
	}
	if _, err := coll.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if v, _ := coll.Lanes(20); v.Lanes[3].Enabled {
		t.Fatalf("leg 4 is not down after the write")
	}

	o, err := breakout.ParseOptions(map[string]string{"parent": "sw", "cage": "20", "mac": laneSwitchMAC, "name": name})
	if err != nil {
		t.Fatal(err)
	}
	lanes := breakout.New(o, coll, coll)
	lanes.Log = logger
	snap, err := lanes.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The lane switch's port table: leg N on port N, by the leg's label.
	for i, want := range []string{"Ethernet79", "Ethernet78", "Ethernet77", "Ethernet76"} {
		p := snap.Ports[i]
		if p.Index != i+1 || p.IfName != want || lanes.PortName(p) != fmt.Sprintf("Eth20/%d", i+1) {
			t.Errorf("port %d: %s %q, want %s Eth20/%d", p.Index, p.IfName, lanes.PortName(p), want, i+1)
		}
	}
	if p := snap.Ports[4]; p.Index != 5 || p.IfName != "Ethernet76" || lanes.PortName(p) != "Eth20" {
		t.Errorf("uplink: %d %s %q", p.Index, p.IfName, lanes.PortName(p))
	}

	dir := t.TempDir()
	before, err := os.ReadFile(filepath.Join("..", "..", "docs", "fixtures", "sonic-igmp-202511.20261116-6c8eb1cf7", "layout-cage20-20261124.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, LayoutFile), before, 0o600); err != nil {
		t.Fatal(err)
	}
	defaults := map[int][]string{}
	for _, p := range snap.Ports {
		defaults[p.Index] = append(lanes.DefaultPortNames(p), fmt.Sprintf("Port %d", p.Index))
	}
	// A restart: the state holds the push as applied before the new build.
	desc := inform.Descriptor{MAC: snap.System.MAC}
	st := device.State{Adopted: true, Key: "0123456789abcdef0123456789abcdef", CfgVersion: held.ver, SystemCfg: held.cfg}
	sess := device.NewSession(desc, "http://192.0.2.1:8080/inform", st, nil, time.Now())
	sess.SetSnapshot(snap)
	l, err := New(desc, sess, Config{Logger: logger, Collector: lanes, Controller: lanes, StateDir: dir, DefaultPortNames: defaults})
	if err != nil {
		t.Fatal(err)
	}
	seen := len(fr.Recorded())
	l.collect(context.Background())
	if !strings.Contains(buf.String(), "port layout changed: new, changed or arrived ports [1(Ethernet79/Ethernet79) 2(Ethernet78/Ethernet78) 3(Ethernet77/Ethernet77) 4(Ethernet76/Ethernet76)]") {
		t.Errorf("the renumbering was not seen as fresh ports:\n%s", buf.String())
	}
	l.reconcile(context.Background())
	got := fr.Recorded()[seen:]
	for _, c := range got {
		if strings.Contains(c, "Ethernet76") {
			t.Errorf("leg 4 was written from port 4's stored config: %q", c)
		}
	}
	if !strings.Contains(buf.String(), "port 4 (Ethernet76/Ethernet76) is new since the controller's config and would be changed by it") {
		t.Errorf("port 4 was not withheld:\n%s", buf.String())
	}
	var rec layoutRecord
	b, err := os.ReadFile(filepath.Join(dir, LayoutFile))
	if err == nil {
		err = json.Unmarshal(b, &rec)
	}
	if err != nil {
		t.Fatal(err)
	}
	if want := map[int]string{4: "Ethernet76/Ethernet76"}; !reflect.DeepEqual(rec.Fresh, want) {
		t.Errorf("still fresh after the push: %v, want %v", rec.Fresh, want)
	}
	if rec.Ports[1] != "Ethernet79/Ethernet79" || rec.Ports[4] != "Ethernet76/Ethernet76" {
		t.Errorf("the new baseline: %v", rec.Ports)
	}
	if up, _ := coll.Lanes(20); up.Lanes[3].Enabled {
		t.Errorf("leg 4 came up: %+v", up.Lanes[3])
	}
}
