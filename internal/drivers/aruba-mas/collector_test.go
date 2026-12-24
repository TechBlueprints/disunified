package arubamas

import (
	"context"
	"testing"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

const fixtures = "../../../docs/fixtures/aruba-mas-7.4.1"

func collect(t *testing.T) *devicemodel.Snapshot {
	t.Helper()
	c := &collector{tr: NewFixtureTransport(fixtures)}
	snap, err := c.Collect(context.Background())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	return snap
}

func TestSystemIdentity(t *testing.T) {
	s := collect(t).System
	if s.Vendor != "Aruba" {
		t.Errorf("Vendor = %q", s.Vendor)
	}
	if s.Model != "ArubaS2500-24P" {
		t.Errorf("Model = %q", s.Model)
	}
	if s.Version != "7.4.1.10" {
		t.Errorf("Version = %q", s.Version)
	}
	if s.Serial != "SSJ000000" {
		t.Errorf("Serial = %q", s.Serial)
	}
	if s.MAC != "02:00:00:00:00:02" {
		t.Errorf("MAC = %q", s.MAC)
	}
	if s.Hostname != "host-24" {
		t.Errorf("Hostname = %q", s.Hostname)
	}
	if want := 30*24*time.Hour + 23*time.Hour + 19*time.Minute + 30*time.Second; s.Uptime != want {
		t.Errorf("Uptime = %v, want %v", s.Uptime, want)
	}
	if s.Timezone != "CST" {
		t.Errorf("Timezone = %q", s.Timezone)
	}
	if len(s.NTPServers) != 1 || s.NTPServers[0] != "192.0.2.3" {
		t.Errorf("NTPServers = %v", s.NTPServers)
	}
	if s.MACTableUsed == 0 {
		t.Error("MACTableUsed = 0")
	}
}

func TestNoGateway(t *testing.T) {
	// This switch has no default route and no `ip default-gateway`; the
	// controller must not be told a gateway exists.
	s := collect(t).System
	if s.Gateway != "" || s.GatewayMAC != "" {
		t.Errorf("Gateway = %q / %q, want empty", s.Gateway, s.GatewayMAC)
	}
	if len(s.ARP) == 0 {
		t.Error("ARP table empty")
	}
}

func TestAddressesAndOOB(t *testing.T) {
	s := collect(t).System
	if len(s.Addresses) != 1 {
		t.Fatalf("Addresses = %+v", s.Addresses)
	}
	a := s.Addresses[0]
	if a.Iface != "vlan 20" || a.IP != "192.0.2.1" || a.PrefixLen != 24 {
		t.Errorf("Address = %+v", a)
	}
	if len(s.OOBInterfaces) != 1 {
		t.Fatalf("OOBInterfaces = %+v", s.OOBInterfaces)
	}
	o := s.OOBInterfaces[0]
	if o.Name != "MGMT" || o.Up || o.IP != "" {
		t.Errorf("OOB = %+v", o)
	}
}

func TestPorts(t *testing.T) {
	snap := collect(t)
	if len(snap.Ports) != 28 {
		t.Fatalf("Ports = %d, want 28", len(snap.Ports))
	}
	for i, p := range snap.Ports {
		if p.Index != i+1 {
			t.Fatalf("port %d has Index %d", i, p.Index)
		}
		if !p.Present && p.Index <= 24 {
			t.Errorf("copper port %d not present", p.Index)
		}
		if p.Media == "" {
			t.Errorf("port %d has no media", p.Index)
		}
		if p.MTU == 0 {
			t.Errorf("port %d has no MTU", p.Index)
		}
	}
	// GE0/0/17 (index 18) is a connected access port.
	p21 := snap.Ports[17]
	if !p21.Up || !p21.Enabled {
		t.Errorf("port 18 up=%v enabled=%v", p21.Up, p21.Enabled)
	}
	if p21.SpeedMbps != 1000 || !p21.FullDuplex {
		t.Errorf("port 18 speed %d duplex %v", p21.SpeedMbps, p21.FullDuplex)
	}
	if p21.VLAN.NativeVLAN != 20 || p21.VLAN.Mode != "access" {
		t.Errorf("port 18 VLAN = %+v", p21.VLAN)
	}
	// The SFP+ cages: three carry modules, GE0/1/3 is empty.
	for i, want := range []bool{true, true, true, false} {
		p := snap.Ports[24+i]
		if p.Present != want {
			t.Errorf("SFP+ port %d Present = %v, want %v", 25+i, p.Present, want)
		}
		if p.Media != devicemodel.MediaSFPPlus {
			t.Errorf("SFP+ port %d Media = %v", 25+i, p.Media)
		}
	}
}

// TestPortNames: a port's label is the operator's `description` from the
// switch's own `show interface` ("Interface is <text>"), and the controller's
// generic "Port N" only where ArubaOS left the generated interface name
// there — no extra command, no static map.
func TestPortNames(t *testing.T) {
	snap := collect(t)
	// GE0/0/0 is described "host-9" in the capture.
	if got := snap.Ports[0]; got.Name != "host-9" || got.Description != "host-9" {
		t.Errorf("port 1 Name = %q Description = %q, want host-9", got.Name, got.Description)
	}
	// GE0/0/7 answers "Interface is GE0/0/7" — nobody described it.
	p := snap.Ports[7]
	if p.Description != "" {
		t.Errorf("port 8 Description = %q, want empty for the generated name", p.Description)
	}
	if p.Name != "Port 8" {
		t.Errorf("port 8 Name = %q, want Port 8", p.Name)
	}
	// Every port has some label, and none leaks the vendor interface name.
	for _, q := range snap.Ports {
		if q.Name == "" {
			t.Errorf("port %d has no name", q.Index)
		}
		if q.Name == q.IfName {
			t.Errorf("port %d Name = IfName = %q", q.Index, q.Name)
		}
	}
}

func TestTrunkVLAN(t *testing.T) {
	snap := collect(t)
	// GE0/0/23 (index 24) is the "cisco uplink": trunk, ALL, native 1.
	p := snap.Ports[23]
	if p.VLAN.Mode != "trunk" || !p.VLAN.AllowAll || p.VLAN.NativeVLAN != 1 {
		t.Errorf("port 23 VLAN = %+v", p.VLAN)
	}
	if len(p.VLAN.Allowed) != len(snap.VLANs)-1 {
		t.Errorf("AllowAll expanded to %v, VLANs %v", p.VLAN.Allowed, snap.VLANs)
	}
	// At least one trunk with an explicit allowed list survives as given.
	var explicit bool
	for _, q := range snap.Ports {
		if q.VLAN.Mode == "trunk" && !q.VLAN.AllowAll && len(q.VLAN.Allowed) > 0 {
			explicit = true
		}
	}
	if !explicit {
		t.Error("no trunk with an explicit allowed list")
	}
}

func TestVLANs(t *testing.T) {
	snap := collect(t)
	want := []int{1, 5, 8, 10, 15, 20, 21, 25, 200}
	if len(snap.VLANs) != len(want) {
		t.Fatalf("VLANs = %v", snap.VLANs)
	}
	for i := range want {
		if snap.VLANs[i] != want[i] {
			t.Errorf("VLANs = %v, want %v", snap.VLANs, want)
		}
	}
}

func TestMACTable(t *testing.T) {
	snap := collect(t)
	for _, e := range snap.MACTable {
		if e.VLAN == 0 {
			t.Errorf("entry %s has VLAN 0", e.MAC)
		}
		if e.PortIndex == 0 {
			t.Errorf("entry %s on port 0 did not resolve to a port", e.MAC)
		}
	}
}

func TestLLDPTruncation(t *testing.T) {
	snap := collect(t)
	neigh := map[int]*devicemodel.Neighbor{}
	for _, p := range snap.Ports {
		if p.Neighbor != nil {
			neigh[p.Index] = p.Neighbor
		}
	}
	if len(neigh) == 0 {
		t.Fatal("no LLDP neighbours")
	}
	for idx, n := range neigh {
		if n.SystemName == "" {
			t.Errorf("port %d neighbour has no name", idx)
		}
		// The CLI truncates a MAC chassis id to 16 characters; the driver
		// reports it only when all six octets survived.
		if n.ChassisID != "" && len(n.ChassisID) != 17 {
			t.Errorf("port %d ChassisID = %q", idx, n.ChassisID)
		}
	}
	// The gateway's port sends no LLDP at all.
	if neigh[5] != nil {
		t.Errorf("port 5 has a neighbour, want none: %+v", neigh[5])
	}
}

func TestUplinkFallback(t *testing.T) {
	// The switch's own LLDP cannot name the gateway's port: the gateway sends
	// no LLDP, so the snapshot offers the first bridge neighbour that also
	// routes, and the config file's uplink_port: overrides it.
	snap := collect(t)
	if snap.UplinkFixed {
		t.Error("UplinkFixed set with no uplink_port configured")
	}
	if snap.UplinkHint == 5 {
		t.Error("fallback picked the LLDP-less gateway port")
	}
	if snap.UplinkHint < 1 || snap.UplinkHint > 28 {
		t.Errorf("UplinkHint = %d", snap.UplinkHint)
	}
}

func TestSTP(t *testing.T) {
	s := collect(t).System
	if s.STPMode != "mstp" || s.STPPriority != 32768 {
		t.Errorf("STP = %q / %d", s.STPMode, s.STPPriority)
	}
	if s.STPRoot != "02:00:00:00:00:02" {
		t.Errorf("STPRoot = %q", s.STPRoot)
	}
}

func TestPowerAndTemps(t *testing.T) {
	s := collect(t).System
	if !s.HasTemperature || s.TemperatureC != 56 {
		t.Errorf("Temperature = %v (%v)", s.TemperatureC, s.HasTemperature)
	}
	if len(s.PSUs) != 1 {
		t.Fatalf("PSUs = %+v", s.PSUs)
	}
	psu := s.PSUs[0]
	if !psu.Present || !psu.OK || psu.CapacityW != 580 {
		t.Errorf("PSU = %+v", psu)
	}
	if len(psu.FanRPM) != 2 || psu.FanRPM[0] != 4703 {
		t.Errorf("PSU FanRPM = %v", psu.FanRPM)
	}
	if len(psu.TempsC) != 2 {
		t.Errorf("PSU TempsC = %v", psu.TempsC)
	}
	if s.PowerBudgetW != 580 {
		t.Errorf("PowerBudgetW = %v", s.PowerBudgetW)
	}
	if !s.HasPowerDraw || s.PowerDrawW != 14.8 {
		t.Errorf("PowerDraw = %v (%v)", s.PowerDrawW, s.HasPowerDraw)
	}
	if len(s.Fans) != 0 {
		t.Errorf("Fans = %+v, want none (RPM only)", s.Fans)
	}
}

func TestNoCapabilities(t *testing.T) {
	c := &collector{tr: NewFixtureTransport(fixtures)}
	if _, ok := any(c).(devicemodel.Capable); ok {
		t.Error("read-only collector claims Capable")
	}
}

func TestFixtureMissing(t *testing.T) {
	c := &collector{tr: NewFixtureTransport(t.TempDir())}
	if _, err := c.Collect(context.Background()); err == nil {
		t.Fatal("Collect succeeded with no fixtures")
	}
}

func TestPortIndexOf(t *testing.T) {
	cases := map[string]int{"GE0/0/0": 1, "GE0/0/23": 24, "GE0/1/0": 25, "GE0/1/3": 28, "MGMT": 0, "": 0, "GE0/2/0": 0}
	for name, want := range cases {
		if got := portIndexOf(name); got != want {
			t.Errorf("portIndexOf(%q) = %d, want %d", name, got, want)
		}
	}
}

// TestNamingKeepsGenericLabels: an undescribed port keeps the controller's
// "Port N" rather than gaining the vendor interface name, and the vendor name
// an earlier build wrote is still recognised as ours so the fix replaces it.
func TestNamingKeepsGenericLabels(t *testing.T) {
	d := &device{}
	named := devicemodel.Port{Index: 5, IfName: "GE0/0/4", Description: "opnsense.got.com"}
	if got := d.PortName(named); got != "opnsense.got.com" {
		t.Errorf("described port name = %q", got)
	}
	bare := devicemodel.Port{Index: 8, IfName: "GE0/0/7"}
	if got := d.PortName(bare); got != "Port 8" {
		t.Errorf("undescribed port name = %q, want Port 8", got)
	}
	def := d.DefaultPortNames(bare)
	var hasPort8, hasIfName bool
	for _, n := range def {
		switch n {
		case "Port 8":
			hasPort8 = true
		case "GE0/0/7":
			hasIfName = true
		}
	}
	if !hasPort8 || !hasIfName {
		t.Errorf("DefaultPortNames = %v, want both the generic label and the vendor name", def)
	}
}
