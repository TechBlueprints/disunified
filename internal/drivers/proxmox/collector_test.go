package proxmox

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// loadFixtureRaw is the capture as taken: only the test guest carries a
// port tag, as the cluster looked before the bridge first ran.
func loadFixtureRaw(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "fixtures", "proxmox-9.1.6", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// loadFixture is the capture after the bridge's first poll on that node:
// its guests carry the tags the driver writes (applied to the capture the
// way the cluster would apply them, see FixtureRunner), so tests of the
// steady state see no tag writes.
func loadFixture(t *testing.T, name string) string {
	t.Helper()
	if !strings.HasPrefix(name, "collect-") {
		return loadFixtureRaw(t, name)
	}
	r := &FixtureRunner{Fixture: loadFixtureRaw(t, name)}
	if _, err := NewCollector(r).Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r.Fixture
}

func newTestCollector(t *testing.T, fixture string) (*Collector, *FixtureRunner) {
	t.Helper()
	r := &FixtureRunner{Fixture: loadFixture(t, fixture)}
	c := NewCollector(r)
	c.cycleDelay = time.Millisecond
	c.ManageLLDP = false // the fixture's lldpd config is scrubbed; covered by TestEnsureLLDPWritesConfig
	return c, r
}

// commandsWith returns the recorded commands containing s.
func commandsWith(r *FixtureRunner, s string) []string {
	var out []string
	for _, c := range r.Commands {
		if strings.Contains(c, s) {
			out = append(out, c)
		}
	}
	return out
}

func TestEnsureLLDPWritesConfig(t *testing.T) {
	// The capture already carries the config this driver writes (the node
	// is managed); a node whose lldpd has no config of ours gets a write.
	fx := loadFixture(t, "collect-node2.txt")
	i := strings.Index(fx, "@@@ lldpdconf\npresent\n")
	j := strings.Index(fx[i:], "\n@@@ ")
	unmanaged := fx[:i] + "@@@ lldpdconf\npresent" + fx[i+j:]
	r := &FixtureRunner{Fixture: unmanaged}
	c := NewCollector(r)
	if _, err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := commandsWith(r, "lldpd"); len(w) != 1 || !strings.HasPrefix(w[0], "install -m 644 /dev/stdin /etc/lldpd.d/disunified.conf && systemctl restart lldpd") {
		t.Fatalf("lldpd config not written: %v", r.Commands)
	}
	// The managed node as captured: nothing to write.
	c1, r1 := newTestCollector(t, "collect-node2.txt")
	if _, err := c1.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := commandsWith(r1, "lldpd"); len(w) != 0 {
		t.Errorf("rewrote an up-to-date lldpd config: %v", w)
	}
	// A node without lldpd gets a warning, not a write.
	r2 := &FixtureRunner{Fixture: strings.Replace(fx, "@@@ lldpdconf\npresent\n", "@@@ lldpdconf\n", 1)}
	c2 := NewCollector(r2)
	if _, err := c2.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := commandsWith(r2, "lldpd"); len(w) != 0 {
		t.Errorf("wrote lldpd config on a node without lldpd: %v", w)
	}
}

// vm100 returns VM 100's scrubbed MAC and name from the fixture (the
// scrubber numbers MACs by first appearance, so they move when sections
// are added).
func vm100(t *testing.T, fixture string) (mac, name string) {
	t.Helper()
	sec := sections(loadFixture(t, fixture))
	nics, _ := parseGuestConfigs(sec["qemu"], "qemu")
	for _, n := range nics {
		if n.VMID == 100 && n.Index == 0 {
			// The MAC as written in the config line (case preserved by renderNICOptions).
			raw := strings.SplitN(n.Raw, ",", 2)[0]
			return strings.TrimPrefix(raw, "virtio="), n.Name
		}
	}
	t.Fatal("VM 100 not in fixture")
	return "", ""
}

func portByIf(t *testing.T, snap *devicemodel.Snapshot, ifname string) devicemodel.Port {
	t.Helper()
	for _, p := range snap.Ports {
		if p.IfName == ifname {
			return p
		}
	}
	t.Fatalf("no port %s", ifname)
	return devicemodel.Port{}
}

func TestCollectNode2(t *testing.T) {
	c, _ := newTestCollector(t, "collect-node2.txt")
	snap, err := c.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.Ports) != 54 {
		t.Fatalf("ports = %d, want 54", len(snap.Ports))
	}
	sys := snap.System
	if sys.Vendor != "Proxmox" || sys.Version != "9.1.6" || sys.Hostname != "proxmox-2" || sys.MAC == "" {
		t.Errorf("system = %+v", sys)
	}
	// The node is the switch: its bridge MAC is the device MAC.
	if sys.MAC != "02:00:00:00:00:01" {
		t.Errorf("device MAC = %s, want the bridge's 02:00:00:00:00:01", sys.MAC)
	}
	if !sys.HasTemperature || sys.TemperatureC < 40 || len(sys.Fans) != 4 || !sys.Fans[0].OK {
		t.Errorf("sensors: temp %v fans %+v", sys.TemperatureC, sys.Fans)
	}
	// The capture's hwmon fan labels are empty, so each fan is labelled as
	// the ECS labels its own: "Fan1", no space.
	for i, f := range sys.Fans {
		if want := fmt.Sprintf("Fan%d", i+1); f.Label != want {
			t.Errorf("fan %d label = %q, want %q", i+1, f.Label, want)
		}
	}
	if sys.STPMode != "disabled" || sys.STPPriority != 32768 || !sys.IGMPSnooping[1] {
		t.Errorf("stp/igmp: %+v", sys)
	}
	if sys.MemTotalKB == 0 || sys.MemUsedKB == 0 || sys.Uptime < time.Hour {
		t.Errorf("mem/uptime: %+v", sys)
	}
	if len(sys.Addresses) != 1 || sys.Addresses[0].Iface != "vmbr0" || sys.Addresses[0].PrefixLen != 16 || len(sys.ARP) < 5 || len(sys.LoadAvg) != 3 {
		t.Errorf("reachability: addrs %+v arp %d load %v", sys.Addresses, len(sys.ARP), sys.LoadAvg)
	}

	// Guest ports are numbered cluster-wide in (vmid, net) order.
	p1 := snap.Ports[0]
	if p1.IfName != "vm100-net0" || p1.Index != 1 || !p1.Up || p1.SpeedMbps != 100000 || p1.Media != devicemodel.MediaQSFP28 {
		t.Errorf("port 1 = %+v", p1)
	}
	if p1.Counters.RxBytes == 0 || len(p1.MACs) != 1 || p1.MACs[0].PortIndex != 1 {
		t.Errorf("port 1 counters/macs = %+v %+v", p1.Counters, p1.MACs)
	}
	if !p1.VLAN.AllowAll || p1.VLAN.NativeVLAN != 1 {
		t.Errorf("port 1 vlan = %+v", p1.VLAN)
	}
	// VM 119 lives on proxmox-1: known here, down here, with its config VLANs.
	p := portByIf(t, snap, "vm119-net0")
	if p.Up || !p.Present || p.VLAN.Mode != "access" || p.VLAN.NativeVLAN != 8 || p.Interfaces != nil {
		t.Errorf("vm119-net0 = %+v", p)
	}
	if !strings.HasSuffix(p.Description, " net0") {
		t.Errorf("multi-NIC guest label = %q", p.Description)
	}
	// A firewall-enabled guest's MACs are learned on its fwpr port.
	p = portByIf(t, snap, "vm120-net0")
	if !p.Up || len(p.MACs) != 1 || p.Interfaces[0] != "tap120i0" {
		t.Errorf("vm120-net0 = %+v", p)
	}
	// Unassigned guest slots are empty cages; the primary NIC is the last
	// port, the second NIC two below the host.
	if e := snap.Ports[25]; e.Present || e.IfName != "" || e.Index != 26 {
		t.Errorf("empty slot = %+v", e)
	}
	if e := snap.Ports[48]; e.Present || e.Index != 49 {
		t.Errorf("slot 49 should be empty: %+v", e)
	}
	// A free slot is named "Open-<port>" so it reads as one in the UI, and
	// that name counts as a default once a guest takes the slot. Nothing
	// is reserved for NICs: the two bond slaves hold 54 and 53, so 1-52 are
	// one pool for guests.
	if got := c.PortName(snap.Ports[47]); got != "Open-48" {
		t.Errorf("free slot name = %q", got)
	}
	if got := c.PortName(snap.Ports[50]); got != "Open-51" {
		t.Errorf("free slot name = %q", got)
	}
	if e := snap.Ports[47]; e.Enabled || snap.Ports[48].Enabled {
		t.Errorf("free slots must report disabled: %+v", e)
	}
	if d := c.DefaultPortNames(snap.Ports[0]); len(d) < 3 || d[0] != "Open-1" || d[1] != "VM-Open-1" {
		t.Errorf("slot 1 defaults = %v, want Open-1 (and the earlier VM-Open-1) first", d)
	}
	// The bond's slaves are separate ports at the top, "bond0-1" (active,
	// forwarding) and "bond0-2" (standby: linked, blocking), no LAG.
	u := snap.Ports[53]
	if u.IfName != "bond0-1" || u.Index != 54 || !u.Up || u.SpeedMbps != 100000 || u.LAG != "" || u.STPState != "forwarding" || u.Optic == nil || u.Optic.Part != "QSFP-100G-CU2M" || len(u.Interfaces) != 1 || u.Interfaces[0] != "ens1f0np0" {
		t.Errorf("uplink = %+v", u)
	}
	if s := snap.Ports[52]; s.IfName != "bond0-2" || s.Index != 53 || !s.Up || s.SpeedMbps != 10000 || s.STPState != "blocking" || s.LAG != "" || len(s.MACs) != 0 || s.Media != devicemodel.MediaSFP28 {
		t.Errorf("standby = %+v", s)
	}
	if len(u.SpeedCaps) == 0 || u.SpeedCaps[len(u.SpeedCaps)-1] != 100000 || !u.FECCapable || len(u.MACs) < 50 {
		t.Errorf("uplink caps/macs = %v %v %d", u.SpeedCaps, u.FECCapable, len(u.MACs))
	}
	if u.Health.LinkChanges == 0 {
		t.Errorf("uplink carrier changes not read")
	}
	if snap.UplinkHint != 54 || snap.UplinkPort() != 54 {
		t.Errorf("uplink hint = %d", snap.UplinkHint)
	}
	// eno1 is on the box but under neither the bridge nor the bond: a port
	// with no link, enabled, below the bond's slaves; never the uplink.
	if e := snap.Ports[51]; e.IfName != "eno1" || !e.Enabled || e.Up || e.Index != 52 || len(e.Interfaces) != 1 || e.Media != devicemodel.MediaCopper1G {
		t.Errorf("unattached NIC = %+v", e)
	}
	if snap.UplinkHint == 52 {
		t.Error("an unattached NIC became the uplink")
	}
	for _, idx := range []int{49, 50, 51} {
		if e := snap.Ports[idx-1]; e.Present || e.Index != idx {
			t.Errorf("slot %d should be empty: %+v", idx, e)
		}
	}
	ups := physicalMembers(sections(loadFixture(t, "collect-node2.txt"))["phys"], map[string]ipLink{"bond0": {Ifname: "bond0", Master: "vmbr0", Ifindex: 5}}, parseBonding(sections(loadFixture(t, "collect-node2.txt"))["bonding"]), "vmbr0")
	if cfg, announce := lldpdConfig(ups, func(i int) int { return 54 - i }, "02:00:00:00:00:01"); len(announce) != 1 || announce[0] != "ens1f0np0" || !strings.Contains(cfg, "chassisid 02:00:00:00:00:01") || !strings.Contains(cfg, `ens1f1np1 lldp portidsubtype local "Port 53"`) {
		t.Errorf("lldpd config = %q announce %v", cfg, announce)
	}
	if len(snap.VLANs) < 3 || snap.VLANs[0] != 1 {
		t.Errorf("vlans = %v", snap.VLANs)
	}
	if got := c.DeviceName(snap.System); got != "proxmox-2" {
		t.Errorf("device name = %q", got)
	}
	if c.PortName(p1) != "VM-100" {
		t.Errorf("port name = %q", c.PortName(p1))
	}
}

func TestCollectNode1TaggedGuest(t *testing.T) {
	c, _ := newTestCollector(t, "collect-node1.txt")
	snap, err := c.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p := portByIf(t, snap, "vm119-net0")
	if !p.Up || p.VLAN.Mode != "access" || p.VLAN.NativeVLAN != 8 || p.Interfaces[0] != "tap119i0" {
		t.Errorf("vm119-net0 = %+v", p)
	}
	// The same guest gets the same port on every node.
	c2, _ := newTestCollector(t, "collect-node2.txt")
	snap2, _ := c2.Start(context.Background())
	if portByIf(t, snap2, "vm119-net0").Index != p.Index {
		t.Errorf("port numbering differs between nodes")
	}
}

func TestPortTagGrammar(t *testing.T) {
	cases := map[string]portClaim{
		"unifi.p25.c":                 {Port: 25, Scope: "c", Bridge: "vmbr0"},
		"unifi.p25.h.proxmox-2":       {Port: 25, Scope: "h", Host: "proxmox-2", Bridge: "vmbr0"},
		"unifi.p27.c.net1":            {Port: 27, Scope: "c", Bridge: "vmbr0", NIC: 1},
		"unifi.p3.c.vmbr1":            {Port: 3, Scope: "c", Bridge: "vmbr1"},
		"unifi.p3.h.pve-1.vmbr1.net2": {Port: 3, Scope: "h", Host: "pve-1", Bridge: "vmbr1", NIC: 2},
		"unifi.p3.c.br0":              {Port: 3, Scope: "c", Bridge: "br0"},
		"unifi.p3.c.vnet7.net1":       {Port: 3, Scope: "c", Bridge: "vnet7", NIC: 1},
	}
	for tag, want := range cases {
		got, ok := parseClaim(tag)
		if !ok || got != want {
			t.Errorf("parse %q = %+v %v, want %+v", tag, got, ok, want)
		}
		if got.String() != tag {
			t.Errorf("format %+v = %q, want %q", want, got.String(), tag)
		}
	}
	for _, bad := range []string{"immich", "unifi", "unifi.p25", "unifi.25.c", "unifi.p0.c", "unifi.px.c", "unifi.p25.x", "unifi.p25.h", "unifi.p25.c.net1.vmbr1", "unifi.p25.c.extra.more"} {
		if _, ok := parseClaim(bad); ok {
			t.Errorf("%q parsed as a claim", bad)
		}
	}
	if _, ok := parseClaim("UNIFI.P25.C"); !ok {
		t.Error("tags are case-insensitive in Proxmox")
	}
}

// TestPortsComeFromTags: the fixture's VM 999 carries unifi.p25.c; every
// other guest is untagged. Node 2's bridge keeps 999 at 25, numbers its
// own untagged guests from the lowest free port, tags them (and nothing
// on other nodes), and leaves 999's tag alone.
func TestPortsComeFromTags(t *testing.T) {
	r := &FixtureRunner{Fixture: loadFixtureRaw(t, "collect-node2.txt")}
	c := NewCollector(r)
	snap, err := c.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if p := snap.Ports[24]; p.IfName != "vm999-net0" {
		t.Fatalf("port 25 = %q, want the tagged VM 999", p.IfName)
	}
	if p := snap.Ports[0]; p.IfName != "vm100-net0" {
		t.Errorf("port 1 = %q, want VM 100 (lowest VMID, lowest free port)", p.IfName)
	}
	tagged := commandsWith(r, " --tags ")
	if len(tagged) == 0 {
		t.Fatal("this node's untagged guests were not tagged")
	}
	for _, cmd := range tagged {
		if strings.Contains(cmd, "qm set 999 ") {
			t.Errorf("VM 999's correct tag was rewritten: %s", cmd)
		}
		if strings.Contains(cmd, "qm set 101 ") || strings.Contains(cmd, "qm set 119 ") {
			t.Errorf("a guest on another node was tagged from here: %s", cmd)
		}
	}
	if !strings.Contains(strings.Join(tagged, "\n"), "qm set 100 --tags 'unifi.p1.c'") {
		t.Errorf("VM 100 not tagged unifi.p1.c: %v", tagged)
	}
	// An untagged guest on another node is shown at the port its owner
	// will write (the same computation from the same tags).
	if p := snap.Ports[1]; p.IfName != "vm101-net0" || p.Up {
		t.Errorf("port 2 = %q up=%v, want VM 101 (node 1) down", p.IfName, p.Up)
	}
	// Converged: the tags it wrote (applied to the capture as the cluster
	// would) satisfy the next poll.
	r.Commands = nil
	if _, err := c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if w := commandsWith(r, "--tags"); len(w) != 0 {
		t.Errorf("second poll rewrote tags: %v", w)
	}
}

// TestTagEditsAndDuplicates: a hand-edited tag moves the guest; two guests
// claiming one port leave it with the lower VMID and retag the other.
func TestTagEditsAndDuplicates(t *testing.T) {
	fx := loadFixtureRaw(t, "collect-node2.txt")
	moved := &FixtureRunner{Fixture: strings.Replace(fx, "tags: unifi.p25.c\n", "tags: unifi.p30.c\n", 1)}
	c := NewCollector(moved)
	snap, err := c.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Ports[29].IfName != "vm999-net0" || snap.Ports[24].IfName == "vm999-net0" {
		t.Errorf("edited tag did not move VM 999 to port 30: 30=%q 25=%q", snap.Ports[29].IfName, snap.Ports[24].IfName)
	}
	if w := commandsWith(moved, "qm set 999"); len(w) != 0 {
		t.Errorf("a hand-edited tag was rewritten: %v", w)
	}
	// VM 100 (lower VMID, this node) also claims port 25.
	dup := &FixtureRunner{Fixture: strings.Replace(fx, "## /etc/pve/nodes/proxmox-2/qemu-server/100.conf\n", "## /etc/pve/nodes/proxmox-2/qemu-server/100.conf\ntags: unifi.p25.c\n", 1)}
	c2 := NewCollector(dup)
	snap, err = c2.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.Ports[24].IfName != "vm100-net0" {
		t.Errorf("port 25 = %q, want the lower VMID", snap.Ports[24].IfName)
	}
	var p999 int
	for _, p := range snap.Ports {
		if p.IfName == "vm999-net0" {
			p999 = p.Index
		}
	}
	if p999 == 0 || p999 == 25 {
		t.Fatalf("VM 999 port = %d", p999)
	}
	if w := commandsWith(dup, "qm set 999 --tags"); len(w) != 1 || !strings.Contains(w[0], fmt.Sprintf("'unifi.p%d.c'", p999)) {
		t.Errorf("VM 999 not retagged with its new port %d: %v", p999, w)
	}
}

// TestAssignPortsKeepsForeignTags: the operator's tags and another
// bridge's tags survive a rewrite; malformed and stale "unifi." tags go.
func TestAssignPortsKeepsForeignTags(t *testing.T) {
	c := NewCollector(&FixtureRunner{})
	nics := []guestNIC{
		{Kind: "qemu", VMID: 100, Node: "n1", Index: 0, Bridge: "vmbr0", Tags: []string{"immich", "unifi.p9.c.vmbr1", "unifi.bogus", "unifi.p40.h.n1"}},
		{Kind: "qemu", VMID: 100, Node: "n1", Index: 1, Bridge: "vmbr0", Tags: []string{"immich", "unifi.p9.c.vmbr1", "unifi.bogus", "unifi.p40.h.n1"}},
		{Kind: "lxc", VMID: 200, Node: "n2", Index: 0, Bridge: "vmbr0"},
	}
	slots, retags := c.assignPorts(nics, "n1", 48)
	if slots["qemu/100/net0"] != 1 || slots["qemu/100/net1"] != 2 {
		t.Errorf("slots = %v", slots)
	}
	if slots["lxc/200/net0"] != 3 {
		t.Errorf("an untagged guest on another node should be shown at the port its owner will pick: %v", slots)
	}
	if len(retags) != 1 || retags[0].VMID != 100 || strings.Join(retags[0].Tags, ";") != "immich;unifi.p9.c.vmbr1;unifi.p1.c;unifi.p2.c.net1" {
		t.Errorf("retags = %+v", retags)
	}
	// Node numbering: a tag for another node's switch means the guest
	// migrated here; it gets a port here and the tag names this node.
	c.NodeNumbering = true
	nics = []guestNIC{{Kind: "qemu", VMID: 100, Node: "n1", Index: 0, Bridge: "vmbr0", Tags: []string{"unifi.p7.h.n2"}}}
	slots, retags = c.assignPorts(nics, "n1", 48)
	if slots["qemu/100/net0"] != 1 || len(retags) != 1 || strings.Join(retags[0].Tags, ";") != "unifi.p1.h.n1" {
		t.Errorf("migration: slots=%v retags=%+v", slots, retags)
	}
	// Full: the 49th NIC is not shown.
	nics = nil
	for i := 1; i <= 49; i++ {
		nics = append(nics, guestNIC{Kind: "qemu", VMID: 100 + i, Node: "n1", Index: 0, Bridge: "vmbr0"})
	}
	c.NodeNumbering = false
	slots, _ = c.assignPorts(nics, "n1", 48)
	if len(slots) != 48 {
		t.Errorf("%d NICs got ports, want 48", len(slots))
	}
}

func TestApplyPortsWritesOnlyDiffs(t *testing.T) {
	c, r := newTestCollector(t, "collect-node2.txt")
	snap, err := c.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	all := func(idx int) devicemodel.PortDesired {
		return devicemodel.PortDesired{Index: idx, Enabled: true, VLANSet: true, NativeVLAN: 1, TaggedAll: true}
	}
	// Everything already matches: nothing written.
	var desired []devicemodel.PortDesired
	for _, p := range snap.Ports {
		if p.IfName != "" && !strings.HasPrefix(p.IfName, "ens") && p.VLAN.AllowAll {
			desired = append(desired, all(p.Index))
		}
	}
	n, err := c.ApplyPorts(context.Background(), desired)
	if err != nil || n != 0 || len(r.Commands) != 0 {
		t.Fatalf("converged apply: n=%d err=%v cmds=%v", n, err, r.Commands)
	}
	// Disable port 1 (VM 100 on this node) and put it on native 10 + tagged 20,30.
	d := devicemodel.PortDesired{Index: 1, Enabled: false, VLANSet: true, NativeVLAN: 10, TaggedVLANs: []int{20, 30, 10}}
	if plan := c.PlanPorts(append(desired, d)); len(plan) != 1 || plan[0] != 1 || len(r.Commands) != 0 {
		t.Errorf("plan = %v (commands %v)", plan, r.Commands)
	}
	n, err = c.ApplyPorts(context.Background(), []devicemodel.PortDesired{d})
	if err != nil || n != 1 || len(r.Commands) != 1 {
		t.Fatalf("apply: n=%d err=%v cmds=%v", n, err, r.Commands)
	}
	mac, _ := vm100(t, "collect-node2.txt")
	want := "qm set 100 --net0 'virtio=" + mac + ",bridge=vmbr0,tag=10,trunks=20;30,link_down=1'"
	if r.Commands[0] != want {
		t.Errorf("cmd = %q\nwant %q", r.Commands[0], want)
	}
	// Idempotent: the same intent again writes nothing.
	n, _ = c.ApplyPorts(context.Background(), []devicemodel.PortDesired{d})
	if n != 0 || len(r.Commands) != 1 {
		t.Errorf("second apply wrote %v", r.Commands[1:])
	}
	// A guest on another node is never written from here.
	p := portByIf(t, snap, "vm119-net0")
	n, _ = c.ApplyPorts(context.Background(), []devicemodel.PortDesired{all(p.Index)})
	if n != 0 || len(r.Commands) != 1 {
		t.Errorf("wrote a foreign guest: %v", r.Commands)
	}
	// Back to default: options removed.
	n, _ = c.ApplyPorts(context.Background(), []devicemodel.PortDesired{all(1)})
	if n != 1 || r.Commands[len(r.Commands)-1] != "qm set 100 --net0 'virtio="+mac+",bridge=vmbr0'" {
		t.Errorf("restore = %v", r.Commands)
	}
	// Port cycle: down then back to the (restored) config.
	if err := c.CyclePort(context.Background(), 1); err != nil {
		t.Fatal(err)
	}
	if got := r.Commands[len(r.Commands)-2:]; !strings.HasSuffix(got[0], "link_down=1'") || strings.Contains(got[1], "link_down") {
		t.Errorf("cycle = %v", got)
	}
}

func TestVLANToConfig(t *testing.T) {
	cases := []struct {
		d      devicemodel.PortDesired
		tag    int
		trunks string
	}{
		{devicemodel.PortDesired{NativeVLAN: 1, TaggedAll: true}, 0, ""},
		{devicemodel.PortDesired{NativeVLAN: 8}, 8, ""},
		{devicemodel.PortDesired{NativeVLAN: 8, TaggedVLANs: []int{9, 10, 11, 20}}, 8, "9-11;20"},
		{devicemodel.PortDesired{NativeVLAN: 1, TaggedVLANs: []int{2, 10}}, 0, "2;10"},
		{devicemodel.PortDesired{NativeVLAN: 5, TaggedAll: true}, 5, "2-4094"},
		{devicemodel.PortDesired{NativeVLAN: 1}, 1, ""},
	}
	for _, tc := range cases {
		tag, trunks := vlanToConfig(tc.d)
		if tag != tc.tag || formatVLANRanges(trunks) != tc.trunks {
			t.Errorf("%+v -> tag %d trunks %q, want %d %q", tc.d, tag, formatVLANRanges(trunks), tc.tag, tc.trunks)
		}
	}
	// Round trip through the parser.
	n := parseNICOptions("virtio=AA:BB:CC:DD:EE:FF,bridge=vmbr0,firewall=1,tag=8,trunks=9-11;20,link_down=1,queues=4", "qemu")
	if n.MAC != "aa:bb:cc:dd:ee:ff" || n.Tag != 8 || formatVLANRanges(n.Trunks) != "9-11;20" || !n.LinkDown || !n.Firewall || n.BridgeMember() != "fwpr0p0" {
		t.Errorf("parsed = %+v", n)
	}
	if got := renderNICOptions(n.Raw, n); got != "virtio=AA:BB:CC:DD:EE:FF,bridge=vmbr0,firewall=1,queues=4,tag=8,trunks=9-11;20,link_down=1" {
		t.Errorf("render = %q", got)
	}
}

func TestApplySwitch(t *testing.T) {
	c, r := newTestCollector(t, "collect-node2.txt")
	if _, err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Snooping is on; UniFi wants it off on VLAN 1.
	n, err := c.ApplyDevice(context.Background(), devicemodel.DeviceDesired{IGMPSnooping: map[int]bool{1: false, 10: true}})
	if err != nil || n != 1 || r.Commands[0] != "echo 0 > /sys/class/net/vmbr0/bridge/multicast_snooping" {
		t.Fatalf("igmp: n=%d err=%v cmds=%v", n, err, r.Commands)
	}
	n, _ = c.ApplyDevice(context.Background(), devicemodel.DeviceDesired{IGMPSnooping: map[int]bool{1: false}})
	if n != 0 {
		t.Errorf("igmp not idempotent")
	}
	// NTP under UniFi's control: its servers in the driver's sources file,
	// and the capture's own `pool 2.debian.pool.ntp.org` in chrony.conf
	// commented out (with a restart: a reload keeps a chrony.conf pool), so
	// UniFi's list is the node's.
	n, err = c.ApplyDevice(context.Background(), devicemodel.DeviceDesired{ManageNTP: true, NTPServers: []string{"192.0.2.1", "time.example.net"}})
	want := "install -m 644 /dev/stdin /etc/chrony/sources.d/disunified.sources && sed -i -E 's/^((server|pool) )/#disunified: \\1/' /etc/chrony/chrony.conf && systemctl restart chrony"
	if err != nil || n != 1 || r.Commands[len(r.Commands)-1] != want {
		t.Fatalf("ntp: n=%d err=%v cmds=%q", n, err, r.Commands)
	}
	n, _ = c.ApplyDevice(context.Background(), devicemodel.DeviceDesired{ManageNTP: true, NTPServers: []string{"192.0.2.1", "time.example.net"}})
	if n != 0 {
		t.Errorf("ntp not idempotent")
	}
	// STP requests are logged, not applied.
	n, _ = c.ApplyDevice(context.Background(), devicemodel.DeviceDesired{STPSet: true, STPEnabled: true, STPMode: "rstp"})
	if n != 0 {
		t.Errorf("stp applied")
	}
	if got, _ := c.EnsureVLANs(context.Background(), []int{2, 69, 4000}); got != 0 {
		t.Errorf("ensure vlans created %d", got)
	}
}

// TestLACPBondIsPerMemberLAG models an 802.3ad bond, which no host here has:
// the fixture's active-backup bond is rewritten to LACP mode, so this is the
// driver's best model, not a live capture (docs/drivers/proxmox.md §1b).
func TestLACPBondIsPerMemberLAG(t *testing.T) {
	fixture := strings.Replace(loadFixture(t, "collect-node2.txt"), "Bonding Mode: fault-tolerance (active-backup)", "Bonding Mode: IEEE 802.3ad Dynamic link aggregation", 1)
	r := &FixtureRunner{Fixture: fixture}
	c := NewCollector(r)
	snap, err := c.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	a, b := snap.Ports[53], snap.Ports[52]
	if a.IfName != "bond0-1" || a.LAG != "bond0" || !a.Up || a.SpeedMbps != 100000 || len(a.MACs) < 50 {
		t.Errorf("first member = %+v", a)
	}
	if b.IfName != "bond0-2" || b.LAG != "bond0" || !b.Up || b.SpeedMbps != 10000 || len(b.MACs) != 0 {
		t.Errorf("second member = %+v (MACs belong to the first member only)", b)
	}
	ups := physicalMembers(sections(fixture)["phys"], map[string]ipLink{"bond0": {Ifname: "bond0", Master: "vmbr0", Ifindex: 5}}, parseBonding(sections(fixture)["bonding"]), "vmbr0")
	cfg, announce := lldpdConfig(ups, func(i int) int { return []int{54, 53}[i] }, "02:00:00:00:00:01")
	if len(announce) != 2 || !strings.Contains(cfg, `ens1f0np0 lldp portidsubtype local "Port 54"`) || !strings.Contains(cfg, `ens1f1np1 lldp portidsubtype local "Port 53"`) {
		t.Errorf("lldpd config = %q announce %v", cfg, announce)
	}
}

// TestVLANDeviceOnTheUplink models bond0.10 as the bridge member (not a
// layout any host here has): the port is the device underneath.
func TestVLANDeviceOnTheUplink(t *testing.T) {
	links := map[string]ipLink{
		"bond0":    {Ifname: "bond0", Ifindex: 5},
		"bond0.10": {Ifname: "bond0.10", Ifindex: 9, Master: "vmbr0", Link: "bond0"},
	}
	l := links["bond0.10"]
	l.Linkinfo.InfoKind = "vlan"
	links["bond0.10"] = l
	ups := physicalMembers("ens1f0np0 master=bond0\nens1f1np1 master=bond0\n", links, parseBonding(sections(loadFixture(t, "collect-node2.txt"))["bonding"]), "vmbr0")
	if len(ups) != 2 || ups[0].Name != "bond0.10-1" || ups[0].Member != "bond0.10" || ups[0].Active != "ens1f0np0" || ups[1].Name != "bond0.10-2" || !ups[1].Standby {
		t.Errorf("uplinks = %+v", ups)
	}
}

func TestNodeNumberingKeepsOnlyLocalGuests(t *testing.T) {
	c, _ := newTestCollector(t, "collect-node2.txt")
	c.NodeNumbering = true
	snap, err := c.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var assigned, local int
	for _, p := range snap.Ports[:48] {
		if p.IfName == "" {
			continue
		}
		assigned++
		if len(p.Interfaces) > 0 || !p.Up {
			local++
		}
	}
	if assigned == 0 || assigned >= 24 {
		t.Errorf("node numbering assigned %d guest ports; want only this node's (fewer than the cluster's 24)", assigned)
	}
	for _, p := range snap.Ports[:48] {
		if p.IfName == "vm119-net0" {
			t.Errorf("a guest on another node got a port under node numbering: %+v", p)
		}
	}
	// VM 100 (on this node) keeps port 1 either way.
	if snap.Ports[0].IfName != "vm100-net0" {
		t.Errorf("port 1 = %+v", snap.Ports[0])
	}
}

// withMSTP composes the node capture with the mstpctl captures (real output
// of mstpd 0.2.0-2 on the same node, from a scratch bridge, port renamed to
// the guest's tap): the bridge under user-space STP.
func withMSTP(t *testing.T, bridgeJSON, portsJSON string) string {
	t.Helper()
	s := loadFixture(t, "collect-node2.txt")
	s = strings.Replace(s, "stp_state=0\n", "stp_state=2\n", 1)
	if bridgeJSON == "" {
		bridgeJSON = loadFixture(t, "mstpctl-showbridge.json")
	}
	if portsJSON == "" {
		portsJSON = loadFixture(t, "mstpctl-showportdetail.json")
	}
	return strings.Replace(s, "@@@ lldp\n", "@@@ mstpctl\npresent\n@@@ mstpbridge\n"+bridgeJSON+"\n@@@ mstpports\n"+portsJSON+"\n@@@ lldp\n", 1)
}

func TestSTPUnderMSTPD(t *testing.T) {
	r := &FixtureRunner{Fixture: withMSTP(t, "", "")}
	c := NewCollector(r)
	c.ManageLLDP = false
	snap, err := c.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if caps := c.Capabilities(); !caps.STP || !caps.BPDUGuard || !caps.STPPortCost {
		t.Errorf("capabilities under mstpd = %+v", caps)
	}
	if snap.System.STPMode != "rstp" || snap.System.STPPriority != 61440 {
		t.Errorf("system STP = %s/%d", snap.System.STPMode, snap.System.STPPriority)
	}
	p := snap.Ports[0] // VM 100, tap100i0: the captured port
	if p.STPState != "forwarding" || p.STPRole != "designated" || !p.STPEdge || p.STPPathCost != 2000 || p.BPDUGuard {
		t.Errorf("port 1 STP = state %s role %s edge %v cost %d guard %v", p.STPState, p.STPRole, p.STPEdge, p.STPPathCost, p.BPDUGuard)
	}
	if len(r.Commands) != 0 {
		t.Errorf("a converged bridge was written to: %v", r.Commands)
	}
	// Version follows the controller; priority and STP-off requests do not.
	n, err := c.ApplyDevice(context.Background(), devicemodel.DeviceDesired{STPSet: true, STPEnabled: true, STPMode: "stp", STPPriority: 32768})
	if err != nil || n != 1 || r.Commands[len(r.Commands)-1] != "mstpctl setforcevers vmbr0 stp" {
		t.Errorf("apply stp version: n=%d err=%v cmds=%v", n, err, r.Commands)
	}
	// The version is part of a root command line: only mstpd's own go there.
	before := len(r.Commands)
	n, err = c.ApplyDevice(context.Background(), devicemodel.DeviceDesired{STPSet: true, STPEnabled: true, STPMode: "rstp; id", STPPriority: 32768})
	if err != nil || n != 0 || len(r.Commands) != before {
		t.Errorf("an unknown stp version: n=%d err=%v cmds=%v", n, err, r.Commands[before:])
	}
	// BPDU guard on the guest port.
	n, err = c.ApplyPorts(context.Background(), []devicemodel.PortDesired{{Index: 1, Enabled: true, VLANSet: true, NativeVLAN: 1, TaggedAll: true, BPDUGuard: true}})
	if err != nil || n != 1 || r.Commands[len(r.Commands)-1] != "mstpctl -s" || !strings.Contains(r.Stdins[len(r.Stdins)-1], "setportbpduguard vmbr0 tap100i0 yes") {
		t.Errorf("bpdu guard: n=%d err=%v cmds=%v stdin=%q", n, err, r.Commands, r.Stdins[len(r.Stdins)-1])
	}
	n, _ = c.ApplyPorts(context.Background(), []devicemodel.PortDesired{{Index: 1, Enabled: true, VLANSet: true, NativeVLAN: 1, TaggedAll: true, BPDUGuard: true}})
	if n != 0 {
		t.Errorf("bpdu guard not idempotent")
	}
}

func TestSTPEnforcesPriorityAndEdge(t *testing.T) {
	// A bridge that came up at the default priority with a non-edge tap.
	bridge := strings.Replace(loadFixture(t, "mstpctl-showbridge.json"), "F.000.", "8.000.", -1)
	ports := strings.Replace(loadFixture(t, "mstpctl-showportdetail.json"), `"admin-edge-port":"yes"`, `"admin-edge-port":"no"`, 1)
	r := &FixtureRunner{Fixture: withMSTP(t, bridge, ports)}
	c := NewCollector(r)
	c.ManageLLDP = false
	snap, err := c.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if snap.System.STPPriority != 32768 {
		t.Errorf("priority read = %d", snap.System.STPPriority)
	}
	if len(r.Commands) != 1 || r.Commands[0] != "mstpctl -s" || !strings.Contains(r.Stdins[0], "settreeprio vmbr0 0 15") || !strings.Contains(r.Stdins[0], "setportadminedge vmbr0 tap100i0 yes") {
		t.Errorf("enforcement = %v %q", r.Commands, r.Stdins)
	}
}

func TestNoSTPWithoutMSTPD(t *testing.T) {
	c, r := newTestCollector(t, "collect-node2.txt")
	if _, err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	if caps := c.Capabilities(); caps.STP || caps.BPDUGuard {
		t.Errorf("STP claimed without mstpd: %+v", caps)
	}
	n, _ := c.ApplyDevice(context.Background(), devicemodel.DeviceDesired{STPSet: true, STPEnabled: true, STPMode: "rstp"})
	if n != 0 || len(r.Commands) != 0 {
		t.Errorf("STP applied without mstpd: %d %v", n, r.Commands)
	}
}

// A module's compliance text is ethtool's "Transceiver type" wording
// without its category prefix, cut at 32 characters as a real switch cuts
// the field (docs/wire-shapes.md §8). Each capture has one QSFP28 cable on
// the bond's active slave and one SFP28 cable on its standby, each with one
// "Transceiver type" line.
func TestModuleComplianceText(t *testing.T) {
	cases := []struct {
		capture         string
		active, standby string
	}{
		{"collect-node1.txt", "100G Base-CR4 or 25G Base-CR CA-", "25G Base-CR CA-N"},
		{"collect-node2.txt", "100G Base-CR4 or 25G Base-CR CA-", "25G Base-CR CA-S"},
	}
	for _, tc := range cases {
		c, _ := newTestCollector(t, tc.capture)
		snap, err := c.Start(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, p := range snap.Ports {
			if p.Optic != nil {
				got[p.IfName] = p.Optic.MediaType
				if n := len([]rune(p.Optic.MediaType)); n > 32 {
					t.Errorf("%s %s: compliance %q is %d characters", tc.capture, p.IfName, p.Optic.MediaType, n)
				}
			}
		}
		if len(got) != 2 || got["bond0-1"] != tc.active || got["bond0-2"] != tc.standby {
			t.Errorf("%s: compliance = %q, want bond0-1 %q, bond0-2 %q", tc.capture, got, tc.active, tc.standby)
		}
	}
}

// A forced speed pushed for a guest port has nothing to act on: a guest
// NIC's link has no speed to set. It is ignored with one log line per port
// and speed, and no command; a port left on auto, or forced to the speed
// it already reports, says nothing.
func TestForcedSpeedOnGuestPortIsLogged(t *testing.T) {
	c, r := newTestCollector(t, "collect-node2.txt")
	var buf strings.Builder
	c.Log.SetOutput(&buf)
	snap, err := c.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	// The first guest port on this node, as the capture has it.
	var guest *devicemodel.Port
	c.mu.Lock()
	for i := range snap.Ports {
		if key, ok := c.keyOf[snap.Ports[i].Index]; ok && c.nics[key].Node == c.node {
			guest = &snap.Ports[i]
			break
		}
	}
	c.mu.Unlock()
	if guest == nil {
		t.Fatal("the capture has no guest port on this node")
	}
	want := func(speed int) []devicemodel.PortDesired {
		return []devicemodel.PortDesired{{Index: guest.Index, Enabled: guest.Enabled, SpeedMbps: speed}}
	}
	r.Commands = nil
	buf.Reset()
	if n, err := c.ApplyPorts(context.Background(), want(0)); err != nil || n != 0 || len(r.Commands) != 0 || buf.Len() != 0 {
		t.Fatalf("auto speed: n=%d err=%v cmds=%v log=%q", n, err, r.Commands, buf.String())
	}
	// The port's own speed, the one forced choice its picker offers: the
	// port already runs at it, so nothing is refused and nothing is said.
	if len(guest.SpeedCaps) != 1 {
		t.Fatalf("guest port offers speeds %v, want one", guest.SpeedCaps)
	}
	own := guest.SpeedCaps[0]
	if own == 1000 {
		t.Fatal("the capture's guest runs at 1000 Mb/s; the forced case below needs another speed")
	}
	if n, err := c.ApplyPorts(context.Background(), want(own)); err != nil || n != 0 || len(r.Commands) != 0 || buf.Len() != 0 {
		t.Fatalf("own speed %d: n=%d err=%v cmds=%v log=%q", own, n, err, r.Commands, buf.String())
	}
	for i := 0; i < 2; i++ { // twice: the reconcile runs every inform
		if n, err := c.ApplyPorts(context.Background(), want(1000)); err != nil || n != 0 || len(r.Commands) != 0 {
			t.Fatalf("forced speed: n=%d err=%v cmds=%v", n, err, r.Commands)
		}
	}
	note := fmt.Sprintf("port %d: the controller forces 1000 Mb/s; a guest port has no link speed to set", guest.Index)
	if got := strings.Count(buf.String(), note); got != 1 {
		t.Errorf("the note was logged %d times, want once: %q", got, buf.String())
	}
}
