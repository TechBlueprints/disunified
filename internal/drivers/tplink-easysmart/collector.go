package tplinkeasysmart

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// Collector is the read-only device: Start authenticates and reads every
// field once; Collect builds the neutral snapshot.
type Collector struct {
	tr       Transport
	username string
	password string
	Log      *log.Logger

	token  uint16
	swMAC  [6]byte
	model  string
	logged bool
}

// NewCollector wraps a transport with credentials.
func NewCollector(tr Transport, username, password string) *Collector {
	return &Collector{tr: tr, username: username, password: password, Log: log.Default()}
}

// Compile-time contract: read-only device that declares its (empty) capability set.
var (
	_ devicemodel.Device  = (*Collector)(nil)
	_ devicemodel.Capable = (*Collector)(nil)
)

// Capabilities: none. Phase 1 is read-only; the UI offers port state and
// names only, and every feature bit is false so no control is drawn that
// the driver does not honour.
func (c *Collector) Capabilities() devicemodel.Capabilities {
	return devicemodel.Capabilities{}
}

// Start discovers the switch, authenticates, and returns the first snapshot.
// It fails loudly on no reply, a foreign model, or a rejected login instead
// of returning an empty port table.
func (c *Collector) Start(ctx context.Context) (*devicemodel.Snapshot, error) {
	p, err := c.tr.Exchange(opDiscover, 0, nil)
	if err != nil {
		return nil, fmt.Errorf("tplink-easysmart: discovery: %w", err)
	}
	info := ParseInfo(p)
	if info.Model == "" {
		return nil, fmt.Errorf("tplink-easysmart: discovery reply carried no model")
	}
	if !strings.HasPrefix(info.Model, "TL-SG") {
		return nil, fmt.Errorf("tplink-easysmart: %q is not an Easy Smart switch", info.Model)
	}
	c.model = info.Model
	c.swMAC = p.Header.SwitchMAC
	if sm, ok := c.tr.(interface{ SetSwitchMAC([6]byte) }); ok && c.swMAC != ([6]byte{}) {
		sm.SetSwitchMAC(c.swMAC)
	}
	c.Log.Printf("tplink-easysmart: %s (%s) firmware %s at %s", info.Model, info.Hardware, info.Firmware, info.IP)
	if err := c.login(); err != nil {
		return nil, err
	}
	return c.Collect(ctx)
}

// login reads a write token (TLV 2305) and sends the credentials as the
// set the utility sends to authenticate (TLVs 512/514). Nothing is changed
// on the switch; an error code in the reply is a rejected password (7).
func (c *Collector) login() error {
	p, err := c.tr.Exchange(opGet, 0, []tlv{{Type: tlvWriteToken}})
	if err != nil {
		return fmt.Errorf("tplink-easysmart: token: %w", err)
	}
	if p.Header.Token == 0 {
		return fmt.Errorf("tplink-easysmart: switch issued no write token")
	}
	c.token = p.Header.Token
	r, err := c.tr.Exchange(opSet, c.token, []tlv{
		{Type: tlvUsername, Value: append([]byte(c.username), 0)},
		{Type: tlvPassword, Value: append([]byte(c.password), 0)},
	})
	if err != nil {
		return fmt.Errorf("tplink-easysmart: login: %w", err)
	}
	if r.Header.ErrorCode != errOK {
		return fmt.Errorf("tplink-easysmart: login rejected: error code %d (%s)", r.Header.ErrorCode, errName(r.Header.ErrorCode))
	}
	c.logged = true
	return nil
}

func errName(code int32) string {
	switch code {
	case errOK:
		return "ok"
	case errFlashWrite:
		return "flash write failed"
	case errInvalidIP:
		return "invalid IP"
	case errWrongCredential:
		return "wrong credentials"
	case errAccessDenied:
		return "access denied"
	case errInvalidNetmask:
		return "invalid netmask"
	case errInvalidGateway:
		return "invalid gateway"
	case errTokenOrder:
		return "identity block refused (DHCP flag must lead the set)"
	}
	return "unknown error"
}

// get issues a read for one TLV type.
func (c *Collector) get(typ uint16) (packet, error) {
	p, err := c.tr.Exchange(opGet, c.token, []tlv{{Type: typ}})
	if err != nil {
		return p, fmt.Errorf("tplink-easysmart: get %d: %w", typ, err)
	}
	if p.Header.ErrorCode != errOK {
		return p, fmt.Errorf("tplink-easysmart: get %d: error code %d (%s)", typ, p.Header.ErrorCode, errName(p.Header.ErrorCode))
	}
	return p, nil
}

// Collect reads the switch and builds the snapshot.
func (c *Collector) Collect(ctx context.Context) (*devicemodel.Snapshot, error) {
	if !c.logged {
		if err := c.login(); err != nil {
			return nil, err
		}
	}
	idReply, err := c.get(tlvDescription) // TLV 2 returns the whole identity block
	if err != nil {
		return nil, err
	}
	info := ParseInfo(idReply)
	countReply, err := c.get(tlvPortCount)
	if err != nil {
		return nil, err
	}
	n, err := ParsePortCount(countReply)
	if err != nil {
		return nil, err
	}
	settingsReply, err := c.get(tlvPortSettings)
	if err != nil {
		return nil, err
	}
	statsReply, err := c.get(tlvPortStatistics)
	if err != nil {
		return nil, err
	}
	_, err = c.get(tlv8021QEnabled) // TLV 8704 (also returns the unknown-8707 scalar)
	if err != nil {
		return nil, err
	}
	pvidReply, err := c.get(tlv8021QPVID)
	if err != nil {
		return nil, err
	}

	now := time.Now()
	snap := &devicemodel.Snapshot{TakenAt: now}
	snap.System = devicemodel.System{
		Vendor:   "TP-Link",
		Model:    info.Model,
		MAC:      info.MAC,
		Version:  info.Firmware,
		Hostname: info.Description,
		DHCP:     info.DHCP,
		Gateway:  info.Gateway,
	}
	if info.IP != "" {
		snap.System.Addresses = []devicemodel.IfAddress{{
			IP:        info.IP,
			PrefixLen: maskPrefix(info.Netmask),
		}}
	}

	settings := ParsePortSettings(settingsReply)
	stats := ParsePortStatistics(statsReply)
	pvids := ParsePVID(pvidReply)
	bySetting := map[int]PortSetting{}
	for _, s := range settings {
		bySetting[s.Index] = s
	}
	byStat := map[int]PortStat{}
	for _, s := range stats {
		byStat[s.Index] = s
	}

	for i := 1; i <= n; i++ {
		name := fmt.Sprintf("Port%d", i)
		p := devicemodel.Port{
			Index:   i,
			IfName:  name,
			Name:    name,
			Media:   devicemodel.MediaCopper1G,
			Present: true,
		}
		if s, ok := bySetting[i]; ok {
			p.Enabled = s.Enabled
			p.AutoNeg = s.SpeedCfg == linkAuto
			if !p.AutoNeg {
				p.AdminSpeed, _ = SpeedFromLinkStatus(s.SpeedCfg)
			}
		}
		if s, ok := byStat[i]; ok {
			p.Up = s.LinkStatus != linkDown
			p.SpeedMbps, p.FullDuplex = SpeedFromLinkStatus(s.LinkStatus)
			p.Counters = devicemodel.Counters{
				TxPackets: uint64(s.TxGood),
				TxErrors:  uint64(s.TxBad),
				RxPackets: uint64(s.RxGood),
				RxErrors:  uint64(s.RxBad),
			}
		}
		if v, ok := pvids[i]; ok && v > 0 {
			p.VLAN.NativeVLAN = v
		}
		snap.Ports = append(snap.Ports, p)
	}
	return snap, nil
}

// Close releases the transport.
func (c *Collector) Close() error { return c.tr.Close() }

// maskPrefix turns a dotted netmask into its prefix length.
func maskPrefix(mask string) int {
	if mask == "" {
		return 0
	}
	var a, b, c, d byte
	if _, err := fmt.Sscanf(mask, "%d.%d.%d.%d", &a, &b, &c, &d); err != nil {
		return 0
	}
	v := uint32(a)<<24 | uint32(b)<<16 | uint32(c)<<8 | uint32(d)
	n := 0
	for v&0x80000000 != 0 {
		n++
		v <<= 1
	}
	return n
}
