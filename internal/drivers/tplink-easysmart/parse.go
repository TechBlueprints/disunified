package tplinkeasysmart

import (
	"encoding/binary"
	"fmt"
	"net"
)

// Info is the identity block the switch returns for a get of TLV 2
// (TLVs 1..9) or a discovery reply.
type Info struct {
	Model       string
	Description string
	MAC         string // lower-case colon form
	IP          string
	Netmask     string
	Gateway     string
	Firmware    string
	Hardware    string
	DHCP        bool
}

// PortSetting is one port's entry in a TLV 4096 reply: seven bytes,
// [index][state][trunk][speed_cfg][speed_act][flow_cfg][flow_act].
type PortSetting struct {
	Index    int
	Enabled  bool
	Trunk    int
	SpeedCfg byte
	SpeedAct byte
	FlowCfg  byte
	FlowAct  byte
}

// PortStat is one port's entry in a TLV 16384 reply: nineteen bytes,
// [index][state][link_status] then four big-endian uint32 packet counters
// (TxGood, TxBad, RxGood, RxBad), in the order the switch's web page lists
// them.
type PortStat struct {
	Index      int
	State      byte
	LinkStatus byte
	TxGood     uint32
	TxBad      uint32
	RxGood     uint32
	RxBad      uint32
}

// Speed status codes, from the Easy Smart port setting/statistics pages
// (tlsg10x LinkStatus): 1 is the "auto" configuration value.
const (
	linkDown     = 0
	linkAuto     = 1
	link10Half   = 2
	link10Full   = 3
	link100Half  = 4
	link100Full  = 5
	link1000Full = 6
)

// SpeedFromLinkStatus decodes a link-status code into Mbps and duplex.
func SpeedFromLinkStatus(v byte) (mbps int, full bool) {
	switch v {
	case link10Half:
		return 10, false
	case link10Full:
		return 10, true
	case link100Half:
		return 100, false
	case link100Full:
		return 100, true
	case link1000Full:
		return 1000, true
	}
	return 0, false
}

func asciiString(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}

func ipv4String(b []byte) string {
	if len(b) != 4 {
		return ""
	}
	return net.IPv4(b[0], b[1], b[2], b[3]).String()
}

// tlvsOf returns every TLV of one type, in order.
func tlvsOf(p packet, typ uint16) [][]byte {
	var out [][]byte
	for _, t := range p.TLVs {
		if t.Type == typ {
			out = append(out, t.Value)
		}
	}
	return out
}

// first returns the first TLV of a type, or nil.
func first(p packet, typ uint16) []byte {
	for _, t := range p.TLVs {
		if t.Type == typ {
			return t.Value
		}
	}
	return nil
}

// ParseInfo reads the identity block from a get-2 or discovery reply.
func ParseInfo(p packet) Info {
	var in Info
	if v := first(p, tlvModel); v != nil {
		in.Model = asciiString(v)
	}
	if v := first(p, tlvDescription); v != nil {
		in.Description = asciiString(v)
	}
	if v := first(p, tlvMAC); len(v) == 6 {
		in.MAC = macString(putMAC(v))
	} else {
		in.MAC = macString(p.Header.SwitchMAC)
	}
	in.IP = ipv4String(first(p, tlvIP))
	in.Netmask = ipv4String(first(p, tlvNetmask))
	in.Gateway = ipv4String(first(p, tlvGateway))
	if v := first(p, tlvFirmware); v != nil {
		in.Firmware = asciiString(v)
	}
	if v := first(p, tlvHardware); v != nil {
		in.Hardware = asciiString(v)
	}
	if v := first(p, tlvDHCP); len(v) == 1 {
		in.DHCP = v[0] == 1
	}
	return in
}

// ParsePortCount reads the port count (TLV 10).
func ParsePortCount(p packet) (int, error) {
	v := first(p, tlvPortCount)
	if len(v) != 1 {
		return 0, fmt.Errorf("tplink-easysmart: port count TLV missing or malformed")
	}
	return int(v[0]), nil
}

// ParsePortSettings reads every TLV 4096 entry.
func ParsePortSettings(p packet) []PortSetting {
	var out []PortSetting
	for _, v := range tlvsOf(p, tlvPortSettings) {
		if len(v) < 7 {
			continue
		}
		out = append(out, PortSetting{
			Index:    int(v[0]),
			Enabled:  v[1] == 1,
			Trunk:    int(v[2]),
			SpeedCfg: v[3],
			SpeedAct: v[4],
			FlowCfg:  v[5],
			FlowAct:  v[6],
		})
	}
	return out
}

// ParsePortStatistics reads every TLV 16384 entry.
func ParsePortStatistics(p packet) []PortStat {
	var out []PortStat
	for _, v := range tlvsOf(p, tlvPortStatistics) {
		if len(v) < 19 {
			continue
		}
		out = append(out, PortStat{
			Index:      int(v[0]),
			State:      v[1],
			LinkStatus: v[2],
			TxGood:     binary.BigEndian.Uint32(v[3:7]),
			TxBad:      binary.BigEndian.Uint32(v[7:11]),
			RxGood:     binary.BigEndian.Uint32(v[11:15]),
			RxBad:      binary.BigEndian.Uint32(v[15:19]),
		})
	}
	return out
}

// ParsePVID reads the per-port default VLAN IDs (TLV 8706 entries:
// [index][pvid hi][pvid lo]).
func ParsePVID(p packet) map[int]int {
	out := map[int]int{}
	for _, v := range tlvsOf(p, tlv8021QPVID) {
		if len(v) < 3 {
			continue
		}
		out[int(v[0])] = int(binary.BigEndian.Uint16(v[1:3]))
	}
	return out
}

// Parse8021QEnabled reads whether 802.1Q VLANs are on (TLV 8704).
func Parse8021QEnabled(p packet) bool {
	v := first(p, tlv8021QEnabled)
	return len(v) == 1 && v[0] != 0
}
