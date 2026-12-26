// Package tplinkeasysmart presents a TP-Link TL-SG108E V1 "Easy Smart"
// switch to a UniFi Network controller.
//
// The switch's web UI is unusable on this firmware (every GET answers
// 501 Not implemented), so the driver speaks the native Easy Smart UDP
// configuration protocol that TP-Link's Easy Smart Configuration Utility
// uses: 32-byte big-endian header, big-endian TLVs, the whole datagram
// RC4-obfuscated with a fixed 256-byte key (obfuscation, not security:
// the key is public, see pklaus/smrt and janisstreib/tp-link-intercept).
//
// Wire facts verified live against TL-SG108E hardware 1.0, firmware
// 1.1.2 Build 20141017 Rel.50749 (see docs/drivers/tplink-easysmart.md):
//
//   - switch listens on UDP 29808; the utility sends from 29808 and
//     receives on 29809, so the driver binds one socket per port
//   - every request goes to the switch's unicast address, its subnet
//     broadcast and 255.255.255.255; the reply echoes the request's
//     sequence number, which is how duplicates are discarded
//   - opcodes: 0 discover, 1 get, 2 reply to discover/get, 3 set, 4 reply to set
//   - a get carries one empty TLV naming the field wanted
//   - the get of TLV 2 returns the whole identity block (1..9)
//   - a get whose header switch_mac is all-zeroes is dropped silently:
//     the switch must be named by its own MAC (learned from discovery)
//   - a write (op 3) needs a single-use token read with TLV 2305; the
//     username/password TLVs 512/514 in a set are how the switch authenticates
//
// Phase 1 is read-only: the driver collects, it implements no write
// interface, and Capabilities claims nothing.
package tplinkeasysmart

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"syscall"
	"time"
)

const (
	udpSwitchPort = 29808
	udpHostPort   = 29809
	headerLen     = 32
	minPacketLen  = headerLen + 4 // header + trailer
)

// Opcodes.
const (
	opDiscover = 0
	opGet      = 1
	opReply    = 2
	opSet      = 3
	opSetReply = 4
)

// TLV types the driver uses. Names follow pklaus/smrt (receive_ids) and the
// TP-Link utility's own field names recorded in docs/drivers/tplink-easysmart.md.
const (
	tlvModel          = 1
	tlvDescription    = 2
	tlvMAC            = 3
	tlvIP             = 4
	tlvNetmask        = 5
	tlvGateway        = 6
	tlvFirmware       = 7
	tlvHardware       = 8
	tlvDHCP           = 9
	tlvPortCount      = 10
	tlvUsername       = 512
	tlvPassword       = 514
	tlvSaveToFlash    = 2304
	tlvWriteToken     = 2305
	tlvPortSettings   = 4096
	tlvPortTrunk      = 4608
	tlvIGMPSnooping   = 4352
	tlvMTUVLAN        = 8192
	tlv8021QEnabled   = 8704
	tlv8021QVLAN      = 8705
	tlv8021QPVID      = 8706
	tlvQoSBasic       = 12288
	tlvQoSBasic2      = 12289
	tlvPortStatistics = 16384
	tlvPortMirror     = 16640
	tlvLoopPrevention = 17152
)

// Error codes from the header's error_code field.
const (
	errOK              = 0
	errFlashWrite      = -2
	errInvalidIP       = 6
	errWrongCredential = 7
	errAccessDenied    = 8
	errInvalidNetmask  = 9
	errInvalidGateway  = 10
	// errTokenOrder is undocumented: the switch returns 3 for a set whose
	// identity block (TLVs 1-9) does not lead with the DHCP flag TLV 9. A set
	// to any other settable TLV in any order is accepted, so 3 is the
	// identity block's own refusal, not a credential or token failure.
	errTokenOrder = 3
)

// rc4Key is the fixed obfuscation key TP-Link's utility uses. Public in
// pklaus/smrt (protocol.py) and janisstreib/tp-link-intercept; it is not a
// credential and nothing here treats it as one.
var rc4Key = [256]byte{
	191, 155, 227, 202, 99, 162, 79, 104, 49, 18, 190, 164, 30,
	76, 189, 131, 23, 52, 86, 106, 207, 125, 126, 169, 196, 28, 172, 58,
	188, 132, 160, 3, 36, 120, 144, 168, 12, 231, 116, 44, 41, 97, 108,
	213, 42, 198, 32, 148, 218, 107, 247, 112, 204, 14, 66, 68, 91, 224,
	206, 235, 33, 130, 203, 178, 1, 134, 199, 78, 249, 123, 7, 145, 73,
	208, 209, 100, 74, 115, 72, 118, 8, 22, 243, 147, 64, 96, 5, 87, 60,
	113, 233, 152, 31, 219, 143, 174, 232, 153, 245, 158, 254, 70, 170,
	75, 77, 215, 211, 59, 71, 133, 214, 157, 151, 6, 46, 81, 94, 136,
	166, 210, 4, 43, 241, 29, 223, 176, 67, 63, 186, 137, 129, 40, 248,
	255, 55, 15, 62, 183, 222, 105, 236, 197, 127, 54, 179, 194, 229,
	185, 37, 90, 237, 184, 25, 156, 173, 26, 187, 220, 2, 225, 0, 240,
	50, 251, 212, 253, 167, 17, 193, 205, 177, 21, 181, 246, 82, 226,
	38, 101, 163, 182, 242, 92, 20, 11, 95, 13, 230, 16, 121, 124, 109,
	195, 117, 39, 98, 239, 84, 56, 139, 161, 47, 201, 51, 135, 250, 10,
	19, 150, 45, 111, 27, 24, 142, 80, 85, 83, 234, 138, 216, 57, 93,
	65, 154, 141, 122, 34, 140, 128, 238, 88, 89, 9, 146, 171, 149, 53,
	102, 61, 114, 69, 217, 175, 103, 228, 35, 180, 252, 200, 192, 165,
	159, 221, 244, 110, 119, 48,
}

// rc4Crypt applies the RC4 keystream to b, copying the key state per call —
// smrt's decode() mutates the key list in place, which corrupts every call
// after the first.
func rc4Crypt(b []byte) []byte {
	var s [256]byte
	copy(s[:], rc4Key[:])
	out := make([]byte, len(b))
	var i, j byte
	for k := range b {
		i++
		j += s[i]
		s[i], s[j] = s[j], s[i]
		out[k] = b[k] ^ s[s[i]+s[j]]
	}
	return out
}

// tlv is one type-length-value element in a packet's payload.
type tlv struct {
	Type  uint16
	Value []byte
}

// header is the 32-byte packet header.
type header struct {
	Version        byte
	OpCode         byte
	SwitchMAC      [6]byte
	HostMAC        [6]byte
	Sequence       uint16
	ErrorCode      int32
	Length         uint16
	FragmentOffset uint16
	Flags          uint16
	Token          uint16
	Checksum       uint32
}

// packet is one decrypted datagram.
type packet struct {
	Header header
	TLVs   []tlv
}

var trailer = [4]byte{0xff, 0xff, 0x00, 0x00}

func putMAC(b []byte) (m [6]byte) {
	if len(b) == 6 {
		copy(m[:], b)
	}
	return m
}

func macString(m [6]byte) string {
	return fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", m[0], m[1], m[2], m[3], m[4], m[5])
}

func parseMAC(s string) ([6]byte, error) {
	var m [6]byte
	hw, err := net.ParseMAC(s)
	if err != nil || len(hw) != 6 {
		return m, fmt.Errorf("invalid MAC %q", s)
	}
	copy(m[:], hw)
	return m, nil
}

// encodePacket builds the plaintext datagram: header, TLVs, trailer.
func encodePacket(h header, tlvs []tlv) []byte {
	body := make([]byte, 0, 64)
	for _, t := range tlvs {
		body = binary.BigEndian.AppendUint16(body, t.Type)
		body = binary.BigEndian.AppendUint16(body, uint16(len(t.Value)))
		body = append(body, t.Value...)
	}
	h.Length = uint16(headerLen + len(body) + len(trailer))
	b := make([]byte, 0, int(h.Length))
	b = append(b, h.Version, h.OpCode)
	b = append(b, h.SwitchMAC[:]...)
	b = append(b, h.HostMAC[:]...)
	b = binary.BigEndian.AppendUint16(b, h.Sequence)
	b = binary.BigEndian.AppendUint32(b, uint32(h.ErrorCode))
	b = binary.BigEndian.AppendUint16(b, h.Length)
	b = binary.BigEndian.AppendUint16(b, h.FragmentOffset)
	b = binary.BigEndian.AppendUint16(b, h.Flags)
	b = binary.BigEndian.AppendUint16(b, h.Token)
	b = binary.BigEndian.AppendUint32(b, h.Checksum)
	b = append(b, body...)
	b = append(b, trailer[:]...)
	return b
}

// decodePacket parses a plaintext datagram into header and TLVs.
func decodePacket(b []byte) (packet, error) {
	var p packet
	if len(b) < minPacketLen {
		return p, fmt.Errorf("short packet (%d bytes)", len(b))
	}
	if b[0] != 1 {
		return p, fmt.Errorf("unsupported protocol version %d", b[0])
	}
	h := &p.Header
	h.Version = b[0]
	h.OpCode = b[1]
	h.SwitchMAC = putMAC(b[2:8])
	h.HostMAC = putMAC(b[8:14])
	h.Sequence = binary.BigEndian.Uint16(b[14:16])
	h.ErrorCode = int32(binary.BigEndian.Uint32(b[16:20]))
	h.Length = binary.BigEndian.Uint16(b[20:22])
	h.FragmentOffset = binary.BigEndian.Uint16(b[22:24])
	h.Flags = binary.BigEndian.Uint16(b[24:26])
	h.Token = binary.BigEndian.Uint16(b[26:28])
	h.Checksum = binary.BigEndian.Uint32(b[28:32])

	rest := b[headerLen:]
	// The trailer is ff ff 00 00 (a TLV of type 0xFFFF, length 0).
	for len(rest) >= 4 {
		typ := binary.BigEndian.Uint16(rest[0:2])
		n := int(binary.BigEndian.Uint16(rest[2:4]))
		if typ == 0xFFFF {
			break
		}
		if len(rest) < 4+n {
			return p, fmt.Errorf("truncated TLV type %d (want %d bytes, have %d)", typ, n, len(rest)-4)
		}
		v := make([]byte, n)
		copy(v, rest[4:4+n])
		p.TLVs = append(p.TLVs, tlv{Type: typ, Value: v})
		rest = rest[4+n:]
	}
	return p, nil
}

// Transport carries protocol packets to and from one switch. The UDP
// transport is the real one; FixtureTransport replays captured replies in
// tests.
type Transport interface {
	// Exchange sends one request and returns its reply.
	Exchange(op byte, token uint16, tlvs []tlv) (packet, error)
	Close() error
}

// UDPTransport is the Easy Smart UDP client. Like the vendor utility it
// sends from a socket bound to 29808 (broadcast enabled) to the switch's
// unicast address, its subnet broadcast and the limited broadcast, and
// receives replies on a socket bound to 29809.
type UDPTransport struct {
	Addr      *net.UDPAddr
	Broadcast *net.UDPAddr // subnet-directed broadcast, optional
	Timeout   time.Duration
	HostMAC   [6]byte
	SwitchMAC [6]byte // learned from discovery; the switch drops gets with a zero one
	send      *net.UDPConn
	recv      *net.UDPConn
	seq       uint16
}

func listenUDP(addr string) (*net.UDPConn, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			if serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); serr != nil {
				return
			}
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
		}); err != nil {
			return err
		}
		return serr
	}}
	pc, err := lc.ListenPacket(context.Background(), "udp4", addr)
	if err != nil {
		return nil, err
	}
	return pc.(*net.UDPConn), nil
}

// NewUDPTransport opens the host sockets: send on 29808, receive on 29809.
func NewUDPTransport(addr *net.UDPAddr, hostMAC [6]byte) (*UDPTransport, error) {
	recv, err := listenUDP(fmt.Sprintf(":%d", udpHostPort))
	if err != nil {
		return nil, fmt.Errorf("tplink-easysmart: bind udp %d: %w", udpHostPort, err)
	}
	send, err := listenUDP(fmt.Sprintf(":%d", udpSwitchPort))
	if err != nil {
		recv.Close()
		return nil, fmt.Errorf("tplink-easysmart: bind udp %d: %w", udpSwitchPort, err)
	}
	return &UDPTransport{Addr: addr, Timeout: 2 * time.Second, HostMAC: hostMAC, send: send, recv: recv}, nil
}

// Close releases both sockets.
func (t *UDPTransport) Close() error {
	var err error
	if t.recv != nil {
		err = t.recv.Close()
	}
	if t.send != nil {
		if e := t.send.Close(); err == nil {
			err = e
		}
	}
	return err
}

// SetSwitchMAC pins the switch's MAC in outgoing headers. The collector
// learns it from the discovery reply: the switch only answers gets that
// name its own MAC in the header (verified on firmware 1.1.2 — a get with
// an all-zero switch MAC is silently dropped).
func (t *UDPTransport) SetSwitchMAC(m [6]byte) { t.SwitchMAC = m }

// Exchange sends one request and waits for its reply. Replies are matched
// on the echoed sequence number (duplicates from the broadcast copies are
// discarded), the reply opcode and, once known, the switch MAC.
// Fragmented replies (fragment_offset != 0) are gathered until the last
// fragment.
func (t *UDPTransport) Exchange(op byte, token uint16, tlvs []tlv) (packet, error) {
	var zero packet
	if t.recv == nil || t.send == nil {
		return zero, errors.New("tplink-easysmart: transport is closed")
	}
	t.seq = (t.seq + 1) % 1000
	h := header{
		Version:   1,
		OpCode:    op,
		SwitchMAC: t.SwitchMAC,
		HostMAC:   t.HostMAC,
		Sequence:  t.seq,
		Token:     token,
	}
	raw := rc4Crypt(encodePacket(h, tlvs))
	dests := []*net.UDPAddr{t.Addr}
	if t.Broadcast != nil {
		dests = append(dests, t.Broadcast)
	}
	dests = append(dests, &net.UDPAddr{IP: net.IPv4bcast, Port: udpSwitchPort})

	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		for _, d := range dests {
			if _, err := t.send.WriteToUDP(raw, d); err != nil {
				lastErr = err
			}
		}
		deadline := time.Now().Add(t.Timeout)
		var all []tlv
		var first packet
		for {
			if err := t.recv.SetReadDeadline(deadline); err != nil {
				return zero, err
			}
			buf := make([]byte, 65535)
			n, _, err := t.recv.ReadFromUDP(buf)
			if err != nil {
				lastErr = err
				break // timeout: re-send and try again
			}
			p, err := decodePacket(rc4Crypt(buf[:n]))
			if err != nil {
				return zero, err
			}
			if p.Header.OpCode != opReply && p.Header.OpCode != opSetReply {
				continue
			}
			if p.Header.Sequence != t.seq {
				continue // stale duplicate from an earlier exchange
			}
			if t.SwitchMAC != ([6]byte{}) && p.Header.SwitchMAC != t.SwitchMAC {
				continue
			}
			if first.Header.Version == 0 {
				first = p
			}
			all = append(all, p.TLVs...)
			if p.Header.FragmentOffset == 0 {
				first.TLVs = all
				return first, nil
			}
		}
	}
	return zero, fmt.Errorf("tplink-easysmart: no reply from %s after 3 attempts: %w", t.Addr, lastErr)
}
