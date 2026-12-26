package tplinkeasysmart

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"strings"
)

// FixtureTLV is one TLV in a captured reply.
type FixtureTLV struct {
	Type uint16 `json:"type"`
	Hex  string `json:"hex"`
}

// fixtureReply is one captured reply.
type fixtureReply struct {
	OpCode    *byte        `json:"op_code"`
	ErrorCode *int32       `json:"error_code"`
	Token     *uint16      `json:"token"`
	TLVs      []FixtureTLV `json:"tlvs"`
}

// FixtureTransport replays a captured Easy Smart reply set
// (docs/fixtures/tplink-easysmart-1.1.2/replies.json, scrubbed) in tests,
// and records every query the driver sent.
type FixtureTransport struct {
	SwitchMAC [6]byte
	Replies   map[string]fixtureReply
	Queries   []string
	closed    bool
}

// LoadFixture reads the fixture file.
func LoadFixture(path string) (*FixtureTransport, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var raw struct {
		SwitchMAC string                  `json:"switch_mac"`
		Replies   map[string]fixtureReply `json:"replies"`
	}
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	m, err := parseMAC(fmt.Sprintf("%s:%s:%s:%s:%s:%s",
		raw.SwitchMAC[0:2], raw.SwitchMAC[2:4], raw.SwitchMAC[4:6],
		raw.SwitchMAC[6:8], raw.SwitchMAC[8:10], raw.SwitchMAC[10:12]))
	if err != nil {
		return nil, err
	}
	return &FixtureTransport{SwitchMAC: m, Replies: raw.Replies}, nil
}

// queryKey names a request the way the fixture file does.
func queryKey(op byte, tlvs []tlv) string {
	switch op {
	case opDiscover:
		return "discover"
	case opSet:
		return "login"
	case opGet:
		if len(tlvs) == 1 {
			if tlvs[0].Type == tlvWriteToken {
				return "token"
			}
			return fmt.Sprintf("get:%d", tlvs[0].Type)
		}
	}
	return "other"
}

// Exchange implements Transport from the fixture.
func (f *FixtureTransport) Exchange(op byte, token uint16, tlvs []tlv) (packet, error) {
	key := queryKey(op, tlvs)
	f.Queries = append(f.Queries, key)
	r, ok := f.Replies[key]
	if !ok {
		return packet{}, fmt.Errorf("fixture: no reply for %q", key)
	}
	p := packet{Header: header{Version: 1, SwitchMAC: f.SwitchMAC}}
	switch {
	case op == opSet:
		p.Header.OpCode = opSetReply
	default:
		p.Header.OpCode = opReply
	}
	if r.OpCode != nil {
		p.Header.OpCode = *r.OpCode
	}
	if r.ErrorCode != nil {
		p.Header.ErrorCode = *r.ErrorCode
	}
	if r.Token != nil {
		p.Header.Token = *r.Token
	} else {
		p.Header.Token = token
	}
	for _, ft := range r.TLVs {
		v, err := hex.DecodeString(strings.TrimSpace(ft.Hex))
		if err != nil {
			return packet{}, fmt.Errorf("fixture %q: TLV %d: %w", key, ft.Type, err)
		}
		p.TLVs = append(p.TLVs, tlv{Type: ft.Type, Value: v})
	}
	return p, nil
}

// Close marks the fixture transport closed.
func (f *FixtureTransport) Close() error { f.closed = true; return nil }
