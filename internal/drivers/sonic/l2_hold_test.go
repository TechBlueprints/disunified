package sonic

import (
	"context"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The VLAN hold (docs/drivers/sonic.md §11.45): while disunified-l2d runs
// spanning tree the driver writes CONFIG_DB STP_EXTERNAL|GLOBAL hold=enabled
// and saves it, on any image (inert without sonic-swss 0006); when spanning
// tree goes off here -- the controller, the dead-man, no mstpd, l2d off --
// the row goes, running and saved, before l2d lets the VLANs go.

// holdRig is the l2 rig with mstpd installed and collect.py's hold section
// as given (nil: a capture from before it).
func holdRig(t *testing.T, h *l2Hold, edit func(*FixtureRunner)) *l2Rig {
	t.Helper()
	return newL2Rig(t, func(fr *FixtureRunner) {
		in := fr.l2Inst()
		in.Mstpd = mstpdVersion + "-"
		in.Hold = h
		fr.setL2Inst(in)
		fr.HoldPatch = true
		if edit != nil {
			edit(fr)
		}
	})
}

func lineAt(s, line string) int {
	for i, l := range strings.Split(s, "\n") {
		if l == line {
			return i
		}
	}
	return -1
}

func TestL2HoldWrittenWhileL2dRunsSpanningTree(t *testing.T) {
	r := holdRig(t, &l2Hold{}, nil)
	if _, err := r.push(rstp, r.ports(nil)); err != nil {
		t.Fatal(err)
	}
	if len(r.fr.L2Scripts) != 1 {
		t.Fatalf("%d l2 scripts, want 1", len(r.fr.L2Scripts))
	}
	s := r.fr.L2Scripts[0]
	start, set, save := lineAt(s, "sudo systemctl restart disunified-l2d"), lineAt(s, holdSet), lineAt(s, configSave)
	if start < 0 || set < 0 || save < 0 || !(start < set && set < save) {
		t.Fatalf("want l2d started, then the hold written, then saved:\n%s", s)
	}
	if h := r.inst().Hold; !h.complete() || h.Instance == "" {
		t.Fatalf("hold after the push: %+v", h)
	}
	if !strings.Contains(r.log.String(), "VLAN hold on") {
		t.Errorf("the log does not say so: %s", r.log.String())
	}
	if cmds, err := r.push(rstp, r.ports(nil)); err != nil || len(cmds) != 0 {
		t.Errorf("a second push wrote %q (%v)", cmds, err)
	}

	// Saved but not running (a config reload of an older saved file put it
	// back the other way round, or an operator deleted the row): put back.
	in := r.inst()
	in.Hold.Running, in.Hold.Instance = "", ""
	r.fr.setL2Inst(in)
	if _, err := r.push(rstp, r.ports(nil)); err != nil {
		t.Fatal(err)
	}
	if s := r.fr.L2Scripts[len(r.fr.L2Scripts)-1]; lineAt(s, holdSet) < 0 {
		t.Errorf("the running row was not written again:\n%s", s)
	}
}

// STP turned off in UniFi: the row goes before l2d's new config and reload,
// so l2d's unmapping never puts a VLAN into the holding instance with
// nothing left to place it.
func TestL2HoldRemovedBeforeL2dLetsGo(t *testing.T) {
	r := holdRig(t, &l2Hold{}, nil)
	if _, err := r.push(rstp, r.ports(nil)); err != nil {
		t.Fatal(err)
	}
	off := devicemodel.DeviceDesired{STPSet: true, STPMode: "rstp", STPPriority: 32768}
	if _, err := r.push(off, r.ports(nil)); err != nil {
		t.Fatal(err)
	}
	s := r.fr.L2Scripts[len(r.fr.L2Scripts)-1]
	del, gone, save := lineAt(s, holdDel), lineAt(s, holdGone), lineAt(s, configSave)
	conf, reload := strings.Index(s, l2ConfPath), lineAt(s, "sudo systemctl reload disunified-l2d")
	if del < 0 || gone < 0 || save < 0 || reload < 0 || conf < 0 {
		t.Fatalf("want the row deleted, waited for, saved, then l2d reloaded:\n%s", s)
	}
	if !(del < gone && gone < save && save < reload) || strings.Index(s, holdDel) > conf {
		t.Fatalf("the hold must go before l2d's config and reload:\n%s", s)
	}
	if h := r.inst().Hold; h.present() || h.Instance != "" {
		t.Fatalf("hold after STP off: %+v", h)
	}
	if r.conf().STP.Enabled {
		t.Fatal("l2.json still runs spanning tree")
	}
	if cmds, err := r.push(off, r.ports(nil)); err != nil || len(cmds) != 0 {
		t.Errorf("a second push wrote %q (%v)", cmds, err)
	}
}

// The dead-man undid spanning tree: the driver keeps it off and the hold
// stays off with it (l2d --deadman removed the row itself; a saved row left
// over is removed here).
func TestL2HoldOffAfterTheDeadman(t *testing.T) {
	r := holdRig(t, &l2Hold{Saved: "enabled"}, func(fr *FixtureRunner) {
		in := fr.l2Inst()
		in.Service = "active"
		in.Conf = &l2Conf{STP: l2STP{Version: "rstp", Priority: 32768}, Deadman: "2026-12-03T02:00:00-0700",
			DHCPRate: l2DHCPRate{Enabled: true, Threshold: dhcpRateThreshold, Rate: dhcpRateCoPP}}
		fr.setL2Inst(in)
	})
	if _, err := r.push(rstp, r.ports(nil)); err != nil {
		t.Fatal(err)
	}
	if h := r.inst().Hold; h.present() {
		t.Fatalf("hold after the dead-man: %+v (scripts %q)", h, r.fr.L2Scripts)
	}
	for _, s := range r.fr.L2Scripts {
		if lineAt(s, holdSet) >= 0 {
			t.Fatalf("the hold was written with spanning tree undone:\n%s", s)
		}
	}
}

// A new image's first boot without mstpd: no VLAN may stay held, or the
// build -- which needs the network -- could never bring spanning tree back.
func TestL2HoldReleasedWithoutMstpd(t *testing.T) {
	r := holdRig(t, &l2Hold{Running: "enabled", Saved: "enabled", Instance: "oid:0x100000000099f"}, func(fr *FixtureRunner) {
		in := fr.l2Inst()
		in.Mstpd = ""
		fr.setL2Inst(in)
	})
	if _, err := r.push(rstp, r.ports(nil)); err != nil {
		t.Fatal(err)
	}
	if r.fr.Builds != 1 {
		t.Errorf("mstpd's build was not started (%d)", r.fr.Builds)
	}
	if h := r.inst().Hold; h.present() || h.Instance != "" {
		t.Fatalf("hold with no mstpd: %+v", h)
	}
	if !strings.Contains(r.log.String(), "VLAN hold off (no mstpd yet)") {
		t.Errorf("log: %s", r.log.String())
	}
}

// options.l2d off: whatever an earlier run left is removed.
func TestL2HoldReleasedWithL2dOff(t *testing.T) {
	r := holdRig(t, &l2Hold{Running: "enabled", Saved: "enabled"}, nil)
	r.c.L2 = false
	if _, err := r.push(rstp, r.ports(nil)); err != nil {
		t.Fatal(err)
	}
	if h := r.inst().Hold; h.present() {
		t.Fatalf("hold with l2d off: %+v", h)
	}
}

// A capture from before the hold (no section): nothing about it is written.
func TestL2HoldUnknownWritesNothing(t *testing.T) {
	r := holdRig(t, nil, nil)
	if _, err := r.push(rstp, r.ports(nil)); err != nil {
		t.Fatal(err)
	}
	for _, s := range r.fr.L2Scripts {
		if strings.Contains(s, "STP_EXTERNAL") || lineAt(s, configSave) >= 0 {
			t.Fatalf("hold lines without a hold section:\n%s", s)
		}
	}
}

// A VLAN in the holding instance is not mapped: a member added to it waits
// for l2d's mapping like one in the default instance.
func TestHeldVLANIsNotOwn(t *testing.T) {
	r := rig202511(t, nil)
	ctx := context.Background()
	if _, err := r.c.EnsureVLANs(ctx, []int{1, 2, 7}); err != nil {
		t.Fatal(err)
	}
	t7 := r.fr.table("asic_vlan_stp")
	if _, ok := t7["Vlan7"]; !ok {
		t.Fatal("the fixture did not record Vlan7")
	}
	t7["Vlan7"] = map[string]string{"stp": "held"}
	r.fr.setTable("asic_vlan_stp", t7)
	r.expect("a member of the held Vlan7", edit(r.baseline(), 3, func(d *devicemodel.PortDesired) { d.TaggedVLANs = []int{7} }),
		append(STPMapWaitLines(7), "sudo config vlan member add 7 Ethernet8", save))
}

func TestHoldSteps(t *testing.T) {
	for _, c := range []struct {
		name      string
		h         *l2Hold
		on        bool
		pre, post []string
	}{
		{"no section", nil, true, nil, nil},
		{"no section, off", nil, false, nil, nil},
		{"absent, on", &l2Hold{}, true, nil, []string{holdSet, configSave}},
		{"absent, off", &l2Hold{}, false, nil, nil},
		{"complete, on", &l2Hold{Running: "enabled", Saved: "enabled", Instance: "oid:0x1"}, true, nil, nil},
		{"running only, on", &l2Hold{Running: "enabled"}, true, nil, []string{configSave}},
		{"saved only, on", &l2Hold{Saved: "enabled"}, true, nil, []string{holdSet, configSave}},
		{"complete, off", &l2Hold{Running: "enabled", Saved: "enabled", Instance: "oid:0x1"}, false, []string{holdDel, holdGone, configSave}, nil},
		{"complete unpatched, off", &l2Hold{Running: "enabled", Saved: "enabled"}, false, []string{holdDel, configSave}, nil},
		{"saved only, off", &l2Hold{Saved: "enabled"}, false, []string{configSave}, nil},
	} {
		pre, post := holdSteps(c.h, c.on)
		if strings.Join(pre, "|") != strings.Join(c.pre, "|") || strings.Join(post, "|") != strings.Join(c.post, "|") {
			t.Errorf("%s: pre %q post %q, want %q %q", c.name, pre, post, c.pre, c.post)
		}
	}
}

// The hold's row is a CONFIG_DB table with no YANG model, and `config
// interface breakout` stops for any such table at a prompt that stdin's
// /dev/null aborts (seen on the VS, §11.45): the port batch takes the row
// out right before the breakout and puts it back right after, inside the
// batch that ends in its save.
func TestBreakoutTakesTheHoldRowOut(t *testing.T) {
	r := rig20261106(t, fixture20261106, func(fr *FixtureRunner) {
		in := fr.l2Inst()
		in.Hold = &l2Hold{Running: "enabled", Saved: "enabled", Instance: "oid:0x100000000099f"}
		fr.setL2Inst(in)
	})
	got, _ := r.apply(speedOn(r.baseline(), 2, 25000)) // fails the test if the batch fails
	out, brk, back := -1, -1, -1
	for i, c := range got {
		switch {
		case c == "sudo "+holdOutCommand:
			out = i
		case strings.HasPrefix(c, "sudo config interface breakout "):
			brk = i
		case c == "sudo "+holdBackCommand:
			back = i
		}
	}
	if out < 0 || brk < 0 || back < 0 || !(out < brk && brk < back) || got[len(got)-1] != save {
		t.Fatalf("want the row out, the breakout, the row back, then the save: %q", got)
	}
	if h := r.fr.l2Inst().Hold; h.Running != "enabled" {
		t.Errorf("the row was not put back: %+v", h)
	}
}
