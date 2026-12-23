package tplinkeasysmart

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// recordingTransport answers reads from a fixed identity block and records
// every set it is sent, so a test can assert the exact order of the fields.
type recordingTransport struct {
	ident   map[uint16][]byte // TLV type -> value the switch reports
	sets    [][]tlv
	setCode int32
}

func (r *recordingTransport) Exchange(op byte, token uint16, tlvs []tlv) (packet, error) {
	switch op {
	case opGet:
		if len(tlvs) == 1 && tlvs[0].Type == tlvWriteToken {
			return packet{Header: header{Token: 4242}}, nil
		}
		return packet{TLVs: identityTLVs(r.ident)}, nil
	case opSet:
		r.sets = append(r.sets, append([]tlv(nil), tlvs...))
		return packet{Header: header{OpCode: opSetReply, ErrorCode: r.setCode}}, nil
	}
	return packet{}, errors.New("unexpected op")
}

func (r *recordingTransport) Close() error { return nil }

func identityTLVs(in map[uint16][]byte) []tlv {
	out := make([]tlv, 0, len(in))
	for k, v := range in {
		out = append(out, tlv{Type: k, Value: v})
	}
	return out
}

// fallbackIdent is the switch's factory-fallback identity: 192.168.0.1/24, no
// gateway, DHCP off.
func fallbackIdent() map[uint16][]byte {
	return map[uint16][]byte{
		tlvModel:       []byte("TL-SG108E\x00"),
		tlvDescription: []byte("TL-SG108E\x00"),
		tlvMAC:         {0xc4, 0xe9, 0x84, 0xd3, 0x77, 0x57},
		tlvIP:          {192, 168, 0, 1},
		tlvNetmask:     {255, 255, 255, 0},
		tlvGateway:     {0, 0, 0, 0},
		tlvFirmware:    []byte("1.1.2 Build 20141017 Rel.50749"),
		tlvHardware:    []byte("TL-SG108E 1.0\x00"),
		tlvDHCP:        {0},
	}
}

// TestApplyAddressDHCPLeadsTheSet pins the rule verified on firmware 1.1.2:
// the DHCP flag (TLV 9) must be the first identity TLV. A set in ascending
// order is refused with error code 3.
func TestApplyAddressDHCPLeadsTheSet(t *testing.T) {
	tr := &recordingTransport{ident: fallbackIdent()}
	c := NewCollector(tr, "admin", "admin")

	// The target subnet has to be one this bridge has an interface on; use
	// the loopback-style /32 of a real local address for a static write.
	var hostIP string
	prefix := 24
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.To4() != nil && !n.IP.IsLoopback() {
			ones, _ := n.Mask.Size()
			hostIP, prefix = n.IP.To4().String(), ones
			break
		}
	}
	if hostIP == "" {
		t.Skip("no non-loopback IPv4 interface")
	}

	changed, err := c.ApplyAddress(context.Background(), devicemodel.AddressDesired{
		IP: hostIP, PrefixLen: prefix,
	})
	if !changed {
		t.Fatal("changed = false, want true")
	}
	// confirm() reads the identity back; the recorder keeps reporting the
	// fallback address, so the read-back mismatch is expected and is not
	// what this test asserts.
	if err == nil {
		t.Log("read-back matched (unexpected: the recorder never applies the change)")
	} else if !strings.Contains(err.Error(), "the set was accepted") {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(tr.sets) != 1 {
		t.Fatalf("sent %d sets, want 1", len(tr.sets))
	}
	set := tr.sets[0]
	// Credentials first, then the identity block, then the save flag.
	if set[0].Type != tlvUsername || set[1].Type != tlvPassword {
		t.Fatalf("set does not lead with the credentials: %d %d", set[0].Type, set[1].Type)
	}
	ident := set[2:]
	if ident[0].Type != tlvDHCP {
		t.Fatalf("first identity TLV is %d, want the DHCP flag %d", ident[0].Type, tlvDHCP)
	}
	var order []uint16
	for _, x := range ident {
		order = append(order, x.Type)
	}
	want := []uint16{tlvDHCP, tlvIP, tlvNetmask, tlvSaveToFlash}
	if len(order) != len(want) {
		t.Fatalf("identity set = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("identity set = %v, want %v", order, want)
		}
	}
}

func TestApplyAddressRefusesOffLinkStatic(t *testing.T) {
	tr := &recordingTransport{ident: fallbackIdent()}
	c := NewCollector(tr, "admin", "admin")
	_, err := c.ApplyAddress(context.Background(), devicemodel.AddressDesired{
		IP: "198.51.100.7", PrefixLen: 24, Gateway: "198.51.100.1",
	})
	if err == nil {
		t.Fatal("an off-link address was accepted")
	}
	if !devicemodel.IsAddressDeclined(err) {
		t.Errorf("off-link refusal is not marked AddressDeclined: %v", err)
	}
	if len(tr.sets) != 0 {
		t.Errorf("an off-link address was written anyway")
	}
}

// TestApplyAddressDHCPStillSendsTheAddressFields pins the second half of the
// ordering rule: a switch to DHCP must still carry TLVs 4/5/6. Sending TLV 9
// with only the save flag is refused with error 3. The switch discards the
// address once DHCP is on, but it will not accept the set without it.
func TestApplyAddressDHCPStillSendsTheAddressFields(t *testing.T) {
	tr := &recordingTransport{ident: fallbackIdent()}
	c := NewCollector(tr, "admin", "admin")
	changed, err := c.ApplyAddress(context.Background(), devicemodel.AddressDesired{DHCP: true})
	if err != nil {
		t.Fatalf("ApplyAddress: %v", err)
	}
	if !changed {
		t.Fatal("changed = false")
	}
	if len(tr.sets) != 1 {
		t.Fatalf("sent %d sets, want 1", len(tr.sets))
	}
	var order []uint16
	for _, x := range tr.sets[0][2:] {
		order = append(order, x.Type)
	}
	want := []uint16{tlvDHCP, tlvIP, tlvNetmask, tlvSaveToFlash}
	if len(order) != len(want) {
		t.Fatalf("identity set = %v, want %v", order, want)
	}
	for i := range want {
		if order[i] != want[i] {
			t.Fatalf("identity set = %v, want %v", order, want)
		}
	}
	if v := tr.sets[0][2].Value[0]; v != 1 {
		t.Errorf("DHCP flag = %d, want 1", v)
	}
}

func TestApplyAddressNoOpWhenAlreadySet(t *testing.T) {
	ident := fallbackIdent()
	ident[tlvDHCP] = []byte{1}
	tr := &recordingTransport{ident: ident}
	c := NewCollector(tr, "admin", "admin")
	changed, err := c.ApplyAddress(context.Background(), devicemodel.AddressDesired{DHCP: true})
	if err != nil {
		t.Fatalf("ApplyAddress: %v", err)
	}
	if changed {
		t.Error("changed = true for a switch already on DHCP")
	}
	if len(tr.sets) != 0 {
		t.Errorf("sent %d sets for a switch already on DHCP", len(tr.sets))
	}
}
