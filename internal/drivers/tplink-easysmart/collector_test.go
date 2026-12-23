package tplinkeasysmart

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

func fixtureTransport(t *testing.T) *FixtureTransport {
	t.Helper()
	f, err := LoadFixture(filepath.Join("..", "..", "..", "docs", "fixtures", "tplink-easysmart-1.1.2", "replies.json"))
	if err != nil {
		t.Fatalf("load fixture: %v", err)
	}
	return f
}

func TestStartAndCollectFromFixture(t *testing.T) {
	tr := fixtureTransport(t)
	c := NewCollector(tr, "admin", "admin")
	snap, err := c.Start(context.Background())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if snap.System.Vendor != "TP-Link" || snap.System.Model != "TL-SG108E" {
		t.Errorf("identity = %s %s", snap.System.Vendor, snap.System.Model)
	}
	if snap.System.MAC != "02:00:00:11:22:33" {
		t.Errorf("MAC = %q", snap.System.MAC)
	}
	if snap.System.Version != "1.1.2 Build 20141017 Rel.50749" {
		t.Errorf("firmware = %q", snap.System.Version)
	}
	if !snap.System.DHCP {
		t.Errorf("DHCP = false, want true")
	}
	if snap.System.Gateway != "192.0.2.1" {
		t.Errorf("gateway = %q", snap.System.Gateway)
	}
	if len(snap.System.Addresses) != 1 || snap.System.Addresses[0].IP != "192.0.2.93" || snap.System.Addresses[0].PrefixLen != 24 {
		t.Errorf("addresses = %+v", snap.System.Addresses)
	}
	if len(snap.Ports) != 8 {
		t.Fatalf("ports = %d, want 8", len(snap.Ports))
	}
	// Port 8 was the only port with a link in the capture: 1000 full duplex.
	p8 := snap.Ports[7]
	if p8.Index != 8 || !p8.Up || p8.SpeedMbps != 1000 || !p8.FullDuplex || !p8.Enabled {
		t.Errorf("port 8 = %+v", p8)
	}
	if p8.Counters.RxPackets == 0 && p8.Counters.TxPackets == 0 {
		t.Errorf("port 8 counters empty")
	}
	p1 := snap.Ports[0]
	if p1.Up || p1.SpeedMbps != 0 || !p1.Enabled {
		t.Errorf("port 1 = %+v", p1)
	}
	if p1.Media != devicemodel.MediaCopper1G || !p1.Present {
		t.Errorf("port 1 media/present = %v/%v", p1.Media, p1.Present)
	}
	if p1.VLAN.NativeVLAN != 1 {
		t.Errorf("port 1 native VLAN = %d, want 1", p1.VLAN.NativeVLAN)
	}
	// Read-only: every capability is false.
	if snap2, err := c.Collect(context.Background()); err != nil || len(snap2.Ports) != 8 {
		t.Errorf("second Collect: %v (%d ports)", err, len(snap2.Ports))
	}
	if caps := c.Capabilities(); caps != (devicemodel.Capabilities{}) {
		t.Errorf("capabilities = %+v, want zero", caps)
	}
	// The wire sequence the driver sends: discover, token, login, then the reads
	// (Collect repeats the six reads).
	want := []string{"discover", "token", "login", "get:2", "get:10", "get:4096", "get:16384", "get:8704", "get:8706"}
	if len(tr.Queries) < len(want) {
		t.Fatalf("queries = %v", tr.Queries)
	}
	for i := range want {
		if tr.Queries[i] != want[i] {
			t.Errorf("query %d = %q, want %q", i, tr.Queries[i], want[i])
		}
	}
	for _, q := range tr.Queries[len(want):] {
		if q == "token" || q == "login" {
			t.Errorf("re-login on Collect: %q", q)
		}
	}
}

func TestPacketEncodeDecodeRoundTrip(t *testing.T) {
	smac, _ := parseMAC("02:00:00:11:22:33")
	hmac, _ := parseMAC("02:00:00:aa:bb:cc")
	h := header{Version: 1, OpCode: opGet, SwitchMAC: smac, HostMAC: hmac, Sequence: 42, Token: 99}
	raw := encodePacket(h, []tlv{{Type: tlvPortCount, Value: nil}})
	if len(raw) != headerLen+4+4 {
		t.Fatalf("encoded length = %d, want %d", len(raw), headerLen+8)
	}
	// The whole datagram is RC4'd on the wire and comes back intact.
	onWire := rc4Crypt(raw)
	back := rc4Crypt(onWire)
	p, err := decodePacket(back)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if p.Header.OpCode != opGet || p.Header.Sequence != 42 || p.Header.Token != 99 {
		t.Errorf("header = %+v", p.Header)
	}
	if p.Header.Length != 40 {
		t.Errorf("length = %d, want 40", p.Header.Length)
	}
	if p.Header.SwitchMAC != smac || p.Header.HostMAC != hmac {
		t.Errorf("MACs wrong")
	}
	if len(p.TLVs) != 1 || p.TLVs[0].Type != tlvPortCount {
		t.Errorf("tlvs = %+v", p.TLVs)
	}
}

func TestRC4KeyNotMutatedBetweenCalls(t *testing.T) {
	in := []byte("0123456789abcdef")
	a := rc4Crypt(in)
	b := rc4Crypt(in)
	if string(a) != string(b) {
		t.Errorf("rc4Crypt is not repeatable")
	}
	if string(rc4Crypt(a)) != string(in) {
		t.Errorf("rc4Crypt is not its own inverse")
	}
}

func TestSpeedDecode(t *testing.T) {
	cases := []struct {
		in   byte
		mbps int
		full bool
	}{
		{linkDown, 0, false}, {linkAuto, 0, false},
		{link10Half, 10, false}, {link10Full, 10, true},
		{link100Half, 100, false}, {link100Full, 100, true},
		{link1000Full, 1000, true}, {9, 0, false},
	}
	for _, c := range cases {
		m, f := SpeedFromLinkStatus(c.in)
		if m != c.mbps || f != c.full {
			t.Errorf("SpeedFromLinkStatus(%d) = %d,%v want %d,%v", c.in, m, f, c.mbps, c.full)
		}
	}
}

func TestParsePortStatistics(t *testing.T) {
	p := packet{TLVs: []tlv{
		{Type: tlvPortStatistics, Value: []byte{
			0x02, 0x01, 0x06,
			0x00, 0x00, 0x00, 0xce,
			0x00, 0x00, 0x00, 0x00,
			0x00, 0x00, 0x03, 0xe8,
			0x00, 0x00, 0x00, 0x01,
		}},
	}}
	st := ParsePortStatistics(p)
	if len(st) != 1 {
		t.Fatalf("stats = %d", len(st))
	}
	s := st[0]
	if s.Index != 2 || s.LinkStatus != 6 || s.TxGood != 206 || s.TxBad != 0 || s.RxGood != 1000 || s.RxBad != 1 {
		t.Errorf("stat = %+v", s)
	}
}

func TestOpenValidation(t *testing.T) {
	ctx := context.Background()
	if _, err := (Driver{}).Open(ctx, devicemodel.DriverConfig{}); err == nil {
		t.Errorf("Open with no url succeeded")
	}
	if _, err := (Driver{}).Open(ctx, devicemodel.DriverConfig{URL: "192.0.2.93"}); err == nil {
		t.Errorf("Open with no credentials succeeded")
	}
}
