package informloop

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jamesbraid/unifi-emu/inform"

	"github.com/TechBlueprints/disunified/internal/device"
	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/TechBlueprints/disunified/internal/drivers/breakout"
	"github.com/TechBlueprints/disunified/internal/drivers/sonic"
)

// A build that renumbers a lane switch's ports (fa3bf0c, deployed
// 2026-11-25: the cable from port 5 to port 1, lane N from port N to N+1)
// starts with the push stored in device.json still in the old numbering.
// The loop reconciles it before the controller's next push; live, on the
// DX010 that took two lanes out of their PortChannel and wrote shifted
// descriptions, and on the Arista the shifted descriptions were read back
// into the controller's port names by the naming step
// (docs/drivers/breakout.md 16.17). The stored push must be held from every
// port whose occupant changed since it was applied, and the controller's
// next push applied as usual (16.20).
//
// The build before fa3bf0c reported the same ports at other indexes: the
// commit changed portOf alone, not a port's interface name or interfaces.
// preRenumberLayout is that build's layout, the inverse of lanePorts.

func oldLanePort(n int) int {
	switch {
	case n == 1:
		return 5
	case n >= 2 && n <= 5:
		return n - 1
	}
	return n
}

func preRenumberLayout(snap *devicemodel.Snapshot) map[int]string {
	old := map[int]string{}
	for idx, id := range portIdentities(snap) {
		old[oldLanePort(idx)] = id
	}
	return old
}

// writeLaneState writes a lane switch's state directory as a bridge left
// it: device.json (adopted, following stored) and, when layout is not nil,
// what the previous run kept for it -- applied_layout in device.json
// (asDevice) or the ports of layout.json. Written as JSON, as on disk.
func writeLaneState(t *testing.T, dir string, stored recordedPush, layout map[int]string, asDevice bool) string {
	t.Helper()
	st := map[string]any{
		"authkey": "0123456789abcdef0123456789abcdef", "adopted": true,
		"cfgversion": stored.ver, "system_cfg": stored.cfg,
	}
	if layout != nil && asDevice {
		st["applied_layout"] = layout
	}
	b, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "device.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if layout != nil && !asDevice {
		b, err := json.Marshal(map[string]any{"signature": "the build before", "ports": layout})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, LayoutFile), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

// startLaneChild starts a lane switch's loop as main does: its state from
// dir/device.json, the startup snapshot on the session, the state
// directory for layout.json.
func startLaneChild(t *testing.T, lanes *breakout.Device, logger *log.Logger, dir string) (*device.Session, *Loop) {
	t.Helper()
	store := &device.Store{Path: filepath.Join(dir, "device.json")}
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	snap, err := lanes.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defaults := map[int][]string{}
	for _, p := range snap.Ports {
		defaults[p.Index] = append(lanes.DefaultPortNames(p), fmt.Sprintf("Port %d", p.Index))
	}
	desc := inform.Descriptor{MAC: snap.System.MAC}
	sess := device.NewSession(desc, "http://192.0.2.1:8080/inform", st, store, time.Now())
	sess.SetSnapshot(snap)
	l, err := New(desc, sess, Config{Logger: logger, Collector: lanes, Controller: lanes, DefaultPortNames: defaults, StateDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	return sess, l
}

// laneWrites are the commands among ws that name one of the lane switch's
// interfaces or a PortChannel.
func laneWrites(snap *devicemodel.Snapshot, ws []string) []string {
	var out []string
	for _, w := range ws {
		hit := strings.Contains(w, "PortChannel")
		for _, p := range snap.Ports {
			for _, ifn := range append([]string{p.IfName}, p.Interfaces...) {
				if ifn != "" && (strings.Contains(w, ifn+" ") || strings.HasSuffix(w, ifn) || strings.Contains(w, ifn+"'") || strings.Contains(w, ifn+"|")) {
					hit = true
				}
			}
		}
		if hit {
			out = append(out, w)
		}
	}
	return out
}

// cage3Lanes is the DX010's cage 3 split to 4x25G as captured on
// 2026-11-15, with a lane switch attached: the cage whose recorded pushes
// name the lanes (Eth3/1..4, the cable Eth3).
func cage3Lanes(t *testing.T) (*sonic.FixtureRunner, *sonic.Collector, *breakout.Device, *log.Logger, *syncBuf) {
	t.Helper()
	fr, err := sonic.NewFixtureRunner(filepath.Join("..", "..", "docs", "fixtures", "sonic-igmp-202511.20261115-6c8eb1cf7", "collect-split-dac.txt"))
	if err != nil {
		t.Fatal(err)
	}
	buf := &syncBuf{}
	logger := log.New(buf, "", 0)
	coll := sonic.NewCollector(fr)
	coll.Log = logger
	coll.L2 = false
	if _, err := coll.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	const name = "sw-cage3"
	if err := coll.AttachLaneSwitch(3, devicemodel.Attachment{MAC: laneSwitchMAC, Name: name}); err != nil {
		t.Fatal(err)
	}
	o, err := breakout.ParseOptions(map[string]string{"parent": "sw", "cage": "3", "mac": laneSwitchMAC, "name": name})
	if err != nil {
		t.Fatal(err)
	}
	lanes := breakout.New(o, coll, coll)
	lanes.Log = logger
	if _, err := lanes.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return fr, coll, lanes, logger, buf
}

// The sonic parent, the state as the Arista's lane switch had it on
// 2026-11-25: device.json written by the build before (no applied layout),
// layout.json kept. The stored push is the controller's seeded push for
// cage 3 as recorded (2026-11-16, the old numbering: Eth3/N on port N, the
// cable Eth3 on port 5).
func TestReplayLaneRenumberHoldsStoredPush(t *testing.T) {
	recorded := laneSwitchPushesAsRecorded(t, "replies-lane-switch-dx010-cage3.ndjson")
	stored := recorded[1]
	if !strings.Contains(stored.cfg, "switch.port.5.name=Eth3\n") || !strings.Contains(stored.cfg, "switch.port.1.name=Eth3/1\n") {
		t.Fatalf("the recording's seeded push is not in the old numbering")
	}
	fr, coll, lanes, logger, buf := cage3Lanes(t)
	snap, err := lanes.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	writeLaneState(t, dir, stored, preRenumberLayout(snap), false)
	sess, l := startLaneChild(t, lanes, logger, dir)

	// Run's first step, before any collect or inform. The push's VLANs
	// are the device's, whatever its numbering (the parent has none of the
	// site's ten yet: collect-split-dac.txt); nothing may reach a lane.
	seen := len(fr.Recorded())
	l.reconcile(context.Background())
	if got := laneWrites(snap, fr.Recorded()[seen:]); len(got) != 0 {
		t.Errorf("the start reconciled the stored push in the old numbering: %q", got)
	}
	if !strings.Contains(buf.String(), "differs from the one the stored push (system_cfg "+stored.ver+") was applied under (layout.json)") {
		t.Errorf("the hold was not logged:\n%s", buf.String())
	}
	// Nothing on a lane for the naming step to copy: each lane's name is
	// still one of its defaults. Live, the Arista's lane 1 took the stored
	// push's port 2 name as its description, and the naming step put it
	// into the controller's name for port 2. The parent reads the switch
	// again first: the lane switch is a view of its last snapshot.
	if _, err := coll.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	after, err := lanes.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range after.Ports {
		if p.IfName == "" || p.Index == breakout.UplinkPort {
			continue
		}
		if name := lanes.PortName(p); !slices.Contains(lanes.DefaultPortNames(p), name) {
			t.Errorf("port %d (%s) would be named %q in the controller", p.Index, p.IfName, name)
		}
	}
	// Every later cycle holds it too, until the controller pushes.
	l.collect(context.Background())
	seen = len(fr.Recorded())
	l.reconcile(context.Background())
	if got := laneWrites(snap, fr.Recorded()[seen:]); len(got) != 0 {
		t.Errorf("a later reconcile wrote the stored push: %q", got)
	}

	// The controller's next push, its overrides moved with their lanes:
	// a later recorded push, renumbered. It goes through the usual way.
	next := laneSwitchPushes(t, "replies-lane-switch-dx010-cage3.ndjson")[2]
	if next.ver == stored.ver {
		t.Fatalf("the recording's third push has the stored push's cfgversion")
	}
	l.collect(context.Background())
	sess.Apply(time.Now(), next.body)
	if !l.applyPending(context.Background()) {
		t.Fatal("the next push was not consumed")
	}
	if v, _, ok := sess.Applied(); !ok || v != next.ver {
		t.Errorf("the next push was not applied: %q (%v)\n%s", v, ok, buf.String())
	}
	if !strings.Contains(buf.String(), "system_cfg "+next.ver+" replaces the stored push") {
		t.Errorf("the hold's end was not logged:\n%s", buf.String())
	}
	if got, want := sess.AppliedLayout(), portIdentities(sess.Snapshot()); !maps.Equal(got, want) {
		t.Errorf("applied layout %v, want the ports as they are %v", got, want)
	}
	l.collect(context.Background())
	seen = len(fr.Recorded())
	l.reconcile(context.Background())
	if got := fr.Recorded()[seen:]; len(got) != 0 {
		t.Errorf("the reconcile after the next push wrote %q", got)
	}
}

// The Arista parent, the state as the DX010's lane switches had it on
// 2026-11-25 had this build been running: device.json with the layout its
// push was applied under, layout.json set aside. The stored push is the
// controller's Flex XG push with ports 2-4 marked Aggregate, recorded in
// the old numbering (lanes 2-4). Reconciled at the start it made channel
// group 1541 of lanes 1-3.
func TestReplayAristaLaneRenumberHoldsStoredAggregate(t *testing.T) {
	r := newAristaLaneRig(t)
	snap, err := r.lanes.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stored := recordedPush{ver: "d4a1a0cac0f5bb83", cfg: readECSPush(t, "system_cfg-flexxg-aggregate.txt")}
	dir := t.TempDir()
	writeLaneState(t, dir, stored, preRenumberLayout(snap), true)
	r.writes()
	logger := log.New(r.log, "", 0)
	sess, l := startLaneChild(t, r.lanes, logger, dir)

	l.reconcile(context.Background())
	if got := r.writes(); len(got) != 0 {
		t.Errorf("the start reconciled the stored push in the old numbering: %q", got)
	}
	if !strings.Contains(r.log.String(), "was applied under (device.json)") {
		t.Errorf("the hold was not logged:\n%s", r.log.String())
	}

	// The controller's next push: the same config, renumbered.
	l.collect(context.Background())
	body, _ := json.Marshal(map[string]string{"_type": "setparam", "system_cfg": lanePorts(stored.cfg), "mgmt_cfg": "cfgversion=e5b2b1dbd1f6cc94\n"})
	sess.Apply(time.Now(), body)
	if !l.applyPending(context.Background()) {
		t.Fatal("the next push was not consumed")
	}
	if got, want := strings.Join(r.writes(), "\n"), aristaFlexXGBatch; got != want {
		t.Errorf("the next push wrote\n%s\nwant\n%s", got, want)
	}
	if v, _, ok := sess.Applied(); !ok || v != "e5b2b1dbd1f6cc94" {
		t.Errorf("the next push was not applied: %q (%v)", v, ok)
	}

	// The record went to device.json: a restart with the switch as the
	// batch left it holds nothing and applies the stored push again.
	r.afterFlexXG()
	st, err := (&device.Store{Path: filepath.Join(dir, "device.json")}).Load()
	if err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(st.AppliedLayout, portIdentities(snap)) {
		t.Errorf("device.json's applied layout %v, want %v", st.AppliedLayout, portIdentities(snap))
	}
	r.log.Reset()
	_, l2 := startLaneChild(t, r.lanes, logger, dir)
	l2.reconcile(context.Background())
	if got := r.writes(); len(got) != 0 {
		t.Errorf("the restart's reconcile wrote %q", got)
	}
	if strings.Contains(r.log.String(), "stored push") {
		t.Errorf("the restart held the stored push:\n%s", r.log.String())
	}
}

// An unchanged layout: a restart applies the stored push again, as before.
// The cage 2 lane switch (sonic) follows the Flex XG aggregate push in the
// numbering it has, recorded as applied under the ports as they are, and
// the start finds the lanes out of it (no PortChannel): the reconcile
// writes the aggregate.
func TestReplayLaneUnchangedLayoutAppliesStoredPush(t *testing.T) {
	r := newLaneRig(t)
	snap, err := r.lanes.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	stored := recordedPush{ver: "d4a1a0cac0f5bb83", cfg: lanePorts(readECSPush(t, "system_cfg-flexxg-aggregate.txt"))}
	dir := t.TempDir()
	writeLaneState(t, dir, stored, portIdentities(snap), true)
	r.writes()
	logger := log.New(r.log, "", 0)
	_, l := startLaneChild(t, r.lanes, logger, dir)
	l.reconcile(context.Background())
	got := strings.Join(r.writes(), "\n")
	if !strings.Contains(got, "portchannel") {
		t.Errorf("the start did not reconcile the stored aggregate: %q", got)
	}
	if strings.Contains(r.log.String(), "stored push") {
		t.Errorf("an unchanged layout held the stored push:\n%s", r.log.String())
	}
}
