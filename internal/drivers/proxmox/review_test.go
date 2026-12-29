package proxmox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

func startOn(t *testing.T, r *FixtureRunner, stateDir string) *Collector {
	t.Helper()
	c := NewCollector(r)
	c.ManageLLDP, c.stateDir = false, stateDir
	if err := c.loadBonds(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return c
}

func bondCommands(cmds []string) []string {
	var out []string
	for _, cmd := range cmds {
		if strings.HasPrefix(cmd, "pvesh") {
			out = append(out, cmd)
		}
	}
	return out
}

// portsAs is a push that says every port is as it is, in no aggregate.
func portsAs(snap *devicemodel.Snapshot) []devicemodel.PortDesired {
	var ds []devicemodel.PortDesired
	for _, p := range snap.Ports {
		ds = append(ds, devicemodel.PortDesired{Index: p.Index, Enabled: p.Enabled, VLANSet: true, NativeVLAN: p.VLAN.NativeVLAN, TaggedAll: p.VLAN.AllowAll, TaggedVLANs: p.VLAN.Allowed})
	}
	return ds
}

const (
	activeBackup = "Bonding Mode: fault-tolerance (active-backup)"
	lacpMode     = "Bonding Mode: IEEE 802.3ad Dynamic link aggregation"
)

// A push without aggregates leaves the owner's LACP bond alone, whichever
// ports it names; only a bond the bridge has on record goes back, after a
// restart too.
func TestOnlyTheBridgesOwnBondIsTurnedBack(t *testing.T) {
	fx := strings.Replace(sameDeviceFixture(t, loadFixture(t, "collect-node2.txt")), activeBackup, lacpMode, 1)
	for _, scope := range []string{"every port", "one port", "none"} {
		r := &FixtureRunner{Fixture: fx}
		c := startOn(t, r, t.TempDir())
		ds := portsAs(c.last)
		switch scope {
		case "one port":
			ds = ds[:1]
		case "none":
			ds = nil
		}
		if _, err := c.ApplyPorts(context.Background(), ds); err != nil {
			t.Errorf("%s: %v", scope, err)
		}
		if got := bondCommands(r.Commands); len(got) != 0 {
			t.Errorf("%s: the owner's bond was written: %q", scope, got)
		}
	}

	dir := t.TempDir()
	r := &FixtureRunner{Fixture: fx}
	c := startOn(t, r, dir)
	bond := ""
	for _, u := range c.uplinks {
		if strings.HasPrefix(u.Member, "bond") {
			bond = u.Member
		}
	}
	if bond == "" {
		t.Fatal("the capture has no bond")
	}
	if err := c.recordBond(bond, true); err != nil {
		t.Fatal(err)
	}
	c = startOn(t, r, dir)
	if _, err := c.ApplyPorts(context.Background(), portsAs(c.last)); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(bondCommands(r.Commands), "\n"); !strings.Contains(got, "active-backup") {
		t.Errorf("the bridge's own bond was not turned back: %q", got)
	}
	if c = startOn(t, &FixtureRunner{Fixture: fx}, dir); c.ownsBond(bond) {
		t.Error("the record outlived the bond")
	}
}

// A damaged record stops the driver: read as empty it would say "not ours".
func TestADamagedBondRecordIsAnError(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, bondsFile), []byte("[\"bo"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := NewCollector(&FixtureRunner{})
	c.stateDir = dir
	if err := c.loadBonds(); err == nil {
		t.Error("the damaged record was read")
	}
}

// An NTP file the node cannot take does not keep the client Block off.
func TestARefusedSettingDoesNotStopTheClientBlock(t *testing.T) {
	r := &FixtureRunner{Fixture: loadFixture(t, "collect-node2-nft.txt")}
	c := startOn(t, r, "")
	r.Fail = func(cmd string) error {
		if strings.Contains(cmd, "/etc/chrony/") {
			return errors.New("exit status 1: No such file or directory")
		}
		return nil
	}
	_, err := c.ApplyDevice(context.Background(), devicemodel.DeviceDesired{ManageNTP: true, NTPServers: []string{"192.0.2.123"},
		BlockedSet: true, BlockedClients: []string{"02:00:00:00:00:aa"}})
	if err == nil {
		t.Error("the refused file was not reported")
	}
	for _, cmd := range r.Commands {
		if strings.HasPrefix(cmd, "nft") {
			return
		}
	}
	t.Errorf("no nft rule was written: %q", r.Commands)
}

// A trunk of any width reads whole, and its guard covers it.
func TestAWideTrunkReadsWhole(t *testing.T) {
	v := brVLANs{}
	add := func(a, b int, flags ...string) {
		v.VLANs = append(v.VLANs, struct {
			VLAN    int      `json:"vlan"`
			VLANEnd int      `json:"vlanEnd"`
			Flags   []string `json:"flags"`
		}{a, b, flags})
	}
	add(1, 0, "PVID", "Egress Untagged")
	add(100, 200)
	got := portVLANOf(v)
	n := 0
	for _, x := range got.Allowed {
		if x >= 100 && x <= 200 {
			n++
		}
	}
	if n != 101 || got.AllowAll {
		t.Errorf("trunk 100-200: %d VLANs, allow all %v", n, got.AllowAll)
	}
	rules := guardRules([]guardPort{{Index: 7, Members: []string{"tap700i0"}, VLAN: got}}, map[int][]string{150: {"192.0.2.1"}})
	if !strings.Contains(fmt.Sprint(rules), "150") {
		t.Errorf("VLAN 150 has no guard: %q", rules)
	}
}

// A container with a static address can be written.
func TestAContainerWithAStaticAddressIsWritten(t *testing.T) {
	fx := loadFixture(t, "collect-node2.txt")
	const head = "@@@ lxc\n"
	i := strings.Index(fx, head) + len(head)
	fx = fx[:i] + "## /etc/pve/nodes/proxmox-2/lxc/990.conf\nhostname: web\nnet0: name=eth0,bridge=vmbr0,hwaddr=02:00:00:00:09:90,ip=192.0.2.50/24,gw=192.0.2.1,type=veth\n" + fx[i:]
	fx = strings.Replace(fx, `"ids": {`, `"ids": { "990": { "node": "proxmox-2", "type": "lxc", "version": 1 },`, 1)
	r := &FixtureRunner{Fixture: fx}
	c := startOn(t, r, "")
	for _, p := range c.last.Ports {
		if p.IfName != "ct990-net0" {
			continue
		}
		if _, err := c.ApplyPorts(context.Background(), []devicemodel.PortDesired{{Index: p.Index, Enabled: false, VLANSet: true, NativeVLAN: 1, TaggedAll: true}}); err != nil {
			t.Fatal(err)
		}
		got := strings.Join(r.Commands, "\n")
		if !strings.Contains(got, "pct set 990") || !strings.Contains(got, "ip=192.0.2.50/24") || !strings.Contains(got, "link_down=1") {
			t.Errorf("wrote %q", r.Commands)
		}
		return
	}
	t.Fatal("the container is not presented")
}

// Port tags on a bridge of any name are read back as written: one round of
// writes, then none.
func TestPortTagsSettleOnAnyBridgeName(t *testing.T) {
	for _, br := range []string{"vmbr1", "br0", "vnet1"} {
		r := &FixtureRunner{Fixture: strings.ReplaceAll(loadFixture(t, "collect-node2.txt"), "vmbr0", br)}
		c := NewCollector(r)
		c.Bridge, c.ManageLLDP = br, false
		for i := 0; i < 3; i++ {
			before := len(r.Commands)
			if _, err := c.Collect(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := r.Commands[before:]; i > 0 && len(got) != 0 {
				t.Errorf("%s, poll %d: %q", br, i+1, got)
			}
		}
	}
}

func TestOneBridgePerNode(t *testing.T) {
	release, err := claimNode("root@node-a.example.net", "vmbr0")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := claimNode("root@node-a.example.net", "vmbr1"); err == nil {
		t.Error("a second bridge of the node was taken")
	}
	other, err := claimNode("root@node-b.example.net", "vmbr1")
	if err != nil {
		t.Errorf("another node: %v", err)
	} else {
		other()
	}
	release()
	again, err := claimNode("root@node-a.example.net", "vmbr1")
	if err != nil {
		t.Fatalf("after the release: %v", err)
	}
	again()
}

// Two CPU sockets are two chips of one name: the hotter one is reported.
func TestTwoSocketsReportTheHotter(t *testing.T) {
	for _, body := range []string{
		"## coretemp\ntemp1_input=95000\ntemp1_max=90000\n## coretemp\ntemp1_input=41000\ntemp1_max=90000\n",
		"## coretemp\ntemp1_input=41000\ntemp1_max=90000\n## coretemp\ntemp1_input=95000\ntemp1_max=90000\n",
	} {
		var sys devicemodel.System
		applyHwmon(&sys, parseHwmon(body))
		if sys.TemperatureC != 95 || !sys.Overheating {
			t.Errorf("%v C, overheating %v", sys.TemperatureC, sys.Overheating)
		}
	}
}

// A bond that was made but not put in the bridge is finished, not made twice.
func TestAHalfMadeBondIsFinished(t *testing.T) {
	r := &FixtureRunner{Fixture: loadFixture(t, "collect-node2.txt")}
	c := startOn(t, r, "")
	nb := devicemodel.Neighbor{ChassisID: "02:00:00:00:00:fe"}
	for i := range c.last.Ports {
		c.last.Ports[i].Neighbor = &nb
	}
	c.bondModes = map[string]string{}
	c.uplinks = map[int]uplink{
		54: {Name: "eno1", Member: "eno1", Active: "eno1", Ifaces: []string{"eno1"}, First: true},
		53: {Name: "eno2", Member: "eno2", Active: "eno2", Ifaces: []string{"eno2"}, First: true},
	}
	broken := true
	r.Fail = func(cmd string) error {
		if broken && strings.Contains(cmd, "/network/vmbr0") {
			return errors.New("exit status 255: 400 Parameter verification failed")
		}
		return nil
	}
	if _, err := c.applyLAG(context.Background(), lagDesired(1)); err == nil {
		t.Fatal("the refused step was not reported")
	}
	broken, r.Commands = false, nil
	if n, err := c.applyLAG(context.Background(), lagDesired(1)); err != nil || n == 0 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	if got := strings.Join(r.Commands, "\n"); strings.Contains(got, "pvesh create") || !strings.Contains(got, "--bridge_ports") {
		t.Errorf("second try: %s", got)
	}
}

// chrony did not take the file: the file alone reads as done, and the next
// apply asks chrony again.
func TestAFailedNTPReloadIsRepeated(t *testing.T) {
	r := &FixtureRunner{Fixture: loadFixture(t, "collect-node2.txt")}
	c := startOn(t, r, "")
	d := devicemodel.DeviceDesired{ManageNTP: true, NTPServers: []string{"192.0.2.123"}}
	r.Fail = func(cmd string) error {
		if strings.Contains(cmd, "chrony") {
			return errors.New("exit status 1")
		}
		return nil
	}
	if _, err := c.ApplyDevice(context.Background(), d); err == nil || !c.ntpRetry {
		t.Fatalf("err %v, to be repeated: %v", err, c.ntpRetry)
	}
	r.Fail = nil
	for i, want := range []bool{true, false, true, false} {
		r.Commands = nil
		if i == 2 {
			c.ntpRetry = true // the file is right by now
		}
		if _, err := c.ApplyDevice(context.Background(), d); err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(strings.Join(r.Commands, "\n"), "systemctl restart chrony"); got != want {
			t.Errorf("apply %d: chrony restarted %v, want %v: %q", i, got, want, r.Commands)
		}
	}
}
