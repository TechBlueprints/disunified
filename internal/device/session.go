// Package device is the device-side inform state machine for one emulated
// UniFi switch, plus the payload it reports.
//
// The state machine is forked from github.com/jamesbraid/unifi-emu/inform
// (session.go, tables.go; MIT, Copyright (c) James Braid) and differs in
// three ways: adoption state persists to disk so a restart does not lose the
// controller's key; the switch tables come from a live devicemodel.Snapshot
// instead of constants; and controller-pushed port config is merged over the
// live table rather than replacing it. The wire format and crypto are used
// unchanged from unifi-emu's inform package.
package device

import (
	"crypto/sha1"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/jamesbraid/unifi-emu/inform"
)

// Session holds the mutable adoption state and renders the inform payload.
// Safe for concurrent use: the inform loop and the collector both touch it.
type Session struct {
	mu sync.Mutex

	desc      inform.Descriptor
	macHeader [6]byte
	st        State
	store     *Store // nil = no persistence
	snap      *devicemodel.Snapshot
	bootTime  time.Time // fallback uptime clock when no snapshot
	locating  bool
	unsaved   bool // the last write of the state failed: write it with the next reply

	versionPinned  bool                // the operator named a version: never follow the switch's
	prevHistory    map[int]portHistory // per port, at the last inform (byte rates, drop-counter growth)
	lastPayload    []byte              // the payload EncodeInform last encrypted, for the record dir
	caps           devicemodel.Capabilities
	smartPowerCaps int             // smart_power_caps claim, SmartPowerCapsNone unless a bridge feature claims a bit
	nutClients     func() []string // addresses of NUT clients served, for nut_client_ips; nil = none
	gatewayIP      string          // reported as gateway_ip; "" = omit
}

// SetUplinkPort marks idx as the uplink in the reported port table (0 = no
// change): the loop re-evaluates the uplink from LLDP on every collect,
// because the neighbour view at startup can be incomplete.
func (s *Session) SetUplinkPort(idx int) {
	if idx <= 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.desc.Ports {
		s.desc.Ports[i].IsUplink = s.desc.Ports[i].PortIdx == idx
	}
}

// SetCapabilities replaces the capability claims (default: DefaultCapabilities).
func (s *Session) SetCapabilities(c devicemodel.Capabilities) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.caps = c
}

// SetSmartPowerCaps sets the smart_power_caps claim a power device makes
// (default SmartPowerCapsNone). Each bit unlocks a system_cfg block the
// controller will push, so a bit is claimed only by a bridge feature that
// honours that block (SmartPowerCapNUTInfo: the NUT server).
func (s *Session) SetSmartPowerCaps(bits int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.smartPowerCaps = bits
}

// SetNUTClients supplies the addresses of the NUT clients currently
// served, reported as nut_client_ips when the capability is claimed.
func (s *Session) SetNUTClients(f func() []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nutClients = f
}

// NewSession starts a device from st (a fresh State means factory-default:
// default key, pending, CBC). informURL is used unless st already carries one
// from a set-adopt. store may be nil.
func NewSession(desc inform.Descriptor, informURL string, st State, store *Store, now time.Time) *Session {
	if st.Key == "" {
		st.Key = inform.DefaultKey
	}
	if st.CfgVersion == "" {
		st.CfgVersion = "0"
	}
	// The controller can move the device to another URL (set-adopt), and that
	// one lasts; but when the operator's own setting has changed since, the
	// operator has moved the controller. A state file from before 2026-12-28
	// does not hold what was configured: the URL in it stands.
	if st.InformURL == "" || (st.ConfiguredURL != "" && st.ConfiguredURL != informURL) {
		st.InformURL = informURL
	}
	if st.ConfiguredURL != informURL {
		st.ConfiguredURL = informURL
		if store != nil && st.Adopted {
			// Best effort: the next change of the state writes it too.
			_ = store.Save(st)
		}
	}
	if st.Firmware != "" {
		// A previous emulated upgrade is still reported — unless the switch
		// itself has been upgraded since, in which case the truth wins. That
		// only applies to a model that reports its own version: for every
		// other the upgrade stands whatever the device runs, and a base
		// recorded by an older build (the device's own string) is dropped.
		if !reportsOwnVersion(desc.Model) {
			st.FirmwareBase = ""
		}
		if st.FirmwareBase == "" || st.FirmwareBase == desc.Version {
			desc.Version = st.Firmware
		} else {
			st.Firmware, st.FirmwareBase = "", ""
		}
	}
	s := &Session{desc: desc, st: st, store: store, bootTime: now, caps: DefaultCapabilities}
	s.macHeader = macHeader(desc.MAC)
	return s
}

func (s *Session) AuthKey() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.Key
}

func (s *Session) InformURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.InformURL
}

func (s *Session) Adopted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.Adopted
}

func (s *Session) UseAESGCM() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.UseAESGCM
}

// Pending returns the config push waiting to be applied, if any.
func (s *Session) Pending() (cfgversion, systemCfg string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.PendingCfgVersion, s.st.PendingSystemCfg, s.st.PendingSystemCfg != ""
}

// Version is the firmware version the bridge tracks for the device: the
// device's own string (EOS "4.26.14M"), an emulated upgrade's target, or the
// operator's -version. The emulated-upgrade logic compares this one; the
// payload carries ReportedVersion.
func (s *Session) Version() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.desc.Version
}

// ReportedVersion is the version the payload carries: Version reduced to
// digits and dots (WireVersion), or the model profile's when it has none.
func (s *Session) ReportedVersion() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return reportedVersion(s.desc.Version, s.desc.Model)
}

// Applied returns the last system_cfg applied to the switch, if any.
func (s *Session) Applied() (cfgversion, systemCfg string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.CfgVersion, s.st.SystemCfg, s.st.SystemCfg != ""
}

// MarkApplied records that the pending push is live on the switch: the
// device starts reporting its cfgversion and the controller stops re-sending.
func (s *Session) MarkApplied(cfgversion string) error {
	s.mu.Lock()
	if s.st.PendingCfgVersion != cfgversion {
		s.mu.Unlock()
		return nil // a newer push superseded it; leave that one pending
	}
	s.st.CfgVersion = cfgversion
	s.st.SystemCfg = s.st.PendingSystemCfg
	s.st.PendingCfgVersion, s.st.PendingSystemCfg = "", ""
	st := s.st.clone()
	s.mu.Unlock()
	if s.store != nil {
		return s.store.Save(st)
	}
	return nil
}

// DHCPPending reports a switch to DHCP the device has still to take.
func (s *Session) DHCPPending() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st.DHCPPending
}

// SetDHCPPending records, and persists, whether a switch to DHCP is still
// to be written to the device.
func (s *Session) SetDHCPPending(pending bool) error {
	s.mu.Lock()
	if s.st.DHCPPending == pending {
		s.mu.Unlock()
		return nil
	}
	s.st.DHCPPending = pending
	st := s.st.clone()
	s.mu.Unlock()
	if s.store != nil {
		return s.store.Save(st)
	}
	return nil
}

// AppliedLayout is the port layout the applied push was last applied or
// reconciled under (State.AppliedLayout); nil when none was recorded.
func (s *Session) AppliedLayout() map[int]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.st.AppliedLayout)
}

// SetAppliedLayout records, and persists when it changed, the port layout
// the applied push was applied or reconciled under. Nothing is recorded
// while no push is applied.
func (s *Session) SetAppliedLayout(layout map[int]string) error {
	s.mu.Lock()
	if s.st.SystemCfg == "" || maps.Equal(s.st.AppliedLayout, layout) {
		s.mu.Unlock()
		return nil
	}
	s.st.AppliedLayout = maps.Clone(layout)
	st := s.st.clone()
	s.mu.Unlock()
	if s.store != nil {
		return s.store.Save(st)
	}
	return nil
}

// Snapshot returns the current switch snapshot (nil before the first poll).
func (s *Session) Snapshot() *devicemodel.Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap
}

// SetSnapshot replaces the switch state the next payload reports.
func (s *Session) SetSnapshot(snap *devicemodel.Snapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.snap = snap
	// A model that reports its own version (the USW Leaf): report the
	// switch's own firmware version, and follow it when the switch is
	// upgraded under a running bridge. An operator's -version wins; so does
	// an emulated upgrade, until the switch's version moves. Every other
	// model reports UniFi firmware numbers only, and nothing follows.
	v := ""
	if snap != nil && reportsOwnVersion(s.desc.Model) {
		v = snap.System.Version
	}
	if v == "" || s.versionPinned {
		return
	}
	if s.st.Firmware != "" {
		if s.st.FirmwareBase == "" || s.st.FirmwareBase == v {
			return // the emulated upgrade still stands
		}
		s.st.Firmware, s.st.FirmwareBase = "", "" // really upgraded: drop the fiction
	}
	s.desc.Version = v
}

// PinVersion freezes the reported firmware version: the operator named one
// (-version / firmware:), so neither the switch nor an emulated upgrade
// changes it.
func (s *Session) PinVersion(v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.versionPinned = true
	s.desc.Version = v // over an upgrade persisted before the pin (NewSession)
}

// takeUpgrade records an emulated upgrade to v (mu held): reported from now
// on and across restarts, unless the operator pinned the version.
func (s *Session) takeUpgrade(v string) {
	if v == "" || s.versionPinned {
		return
	}
	s.desc.Version = v
	s.st.Firmware, s.st.FirmwareBase = v, s.deviceVersion()
}

// deviceVersion is the switch's own version at the last collect, the base
// an emulated upgrade is recorded over; "" for a model that never reports
// its own (the upgrade then stands whatever the device runs).
func (s *Session) deviceVersion() string {
	if s.snap == nil || !reportsOwnVersion(s.desc.Model) {
		return ""
	}
	return s.snap.System.Version
}

// EncodeInform builds the current payload and encrypts it in the negotiated
// mode (AES-GCM once the controller enabled it, AES-CBC before).
func (s *Session) EncodeInform(now time.Time) ([]byte, error) {
	s.mu.Lock()
	payload := s.buildPayload(now)
	s.lastPayload = payload
	key, gcm := s.st.Key, s.st.UseAESGCM
	s.mu.Unlock()
	pkt := &inform.Packet{MAC: s.macHeader, Payload: payload}
	if gcm {
		return pkt.EncodeGCM(key)
	}
	return pkt.Encode(key)
}

// LastPayload is the payload EncodeInform last encrypted, byte for byte (nil
// before the first). The record dir's payload-last.json is written from it:
// building the payload again would not reproduce what was sent, because a
// build moves the per-port history forward -- a second build sees no
// counter growth, so the anomalies bits and byte rates the inform carried
// would read 0 (seen live 2026-11-15, the DHCP-rate alert's inform).
func (s *Session) LastPayload() []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.lastPayload
}

// BuildPayload renders the payload for the current state (for tests/debug).
// Each build moves the per-port history forward, as an inform does.
func (s *Session) BuildPayload(now time.Time) []byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buildPayload(now)
}

func (s *Session) buildPayload(now time.Time) []byte {
	uptime := int64(now.Sub(s.bootTime).Seconds())
	if s.snap != nil && s.snap.System.Uptime > 0 {
		uptime = int64(s.snap.System.Uptime.Seconds())
	}
	// The device's own version string stays in s.desc.Version (the
	// emulated-upgrade logic compares it); the wire carries it as a real
	// device's: digits and dots, at most 13 characters (WireVersion).
	version := reportedVersion(s.desc.Version, s.desc.Model)
	m := map[string]any{
		"mac":            s.desc.MAC,
		"serial":         s.desc.Serial,
		"model":          s.desc.Model,
		"model_display":  s.desc.ModelDisplay,
		"version":        version,
		"ip":             s.desc.IP,
		"hostname":       s.desc.Hostname,
		"inform_url":     s.st.InformURL,
		"uptime":         uptime,
		"time":           now.Unix(),
		"cfgversion":     s.st.CfgVersion,
		"x_authkey":      s.st.Key,
		"default":        !s.st.Adopted,
		"_default_key":   !s.st.Adopted,
		"state":          1,
		"fw_caps":        s.desc.FWCaps,
		"isolated":       false,
		"locating":       s.locating,
		"selfrun_beacon": true,
	}
	// UDAPI config-plane fields go out together or not at all (see
	// docs/feature-map.md): a bare udapi_caps drops the whole capability
	// update on the controller.
	if s.desc.UDAPIVersion != "" {
		m["udapi_version"] = map[string]any{"version": s.desc.UDAPIVersion}
		m["udapi_caps"] = s.desc.UDAPICaps
	}
	if s.st.Adopted {
		// Device-side state 4 = managed. Not the REST stat/device enum.
		m["state"] = 4
		m["bootrom_version"] = "unknown"
		// Identity fields every UniFi switch reports (values are what this
		// controller's own switches send; none of them is a capability).
		m["manufacturer_id"] = 61
		m["required_version"] = "0.1.7"
		m["architecture"] = "x86_64"
		m["kernel_version"] = "4.19.0-12-2-amd64"
		m["board_rev"] = 6
		m["inform_min_interval"] = 30
		m["stats_inform_interval"] = 24
		m["provisioning_timeout"] = 300
		m["reboot_duration"] = 240
		m["upgrade_duration"] = 300
		m["anon_id"] = anonID(s.desc.MAC)
		m["guid"] = anonID("guid " + s.desc.MAC)
		m["hash_id"] = hashID(s.desc.MAC)
		m["boot"] = map[string]any{"id": anonID("boot " + s.desc.MAC + s.bootTime.String())}
		m["bootid"] = -1
		m["dualboot"] = false
		m["fan_emergency"] = 0
		m["time_ms"] = now.Nanosecond() / 1e6
		m["has_eth1"] = false
		m["discovery_response"] = false
		m["ssh_session_table"] = []any{}
		m["network_table"] = []any{}
		m["dhcp_server_table"] = []any{}
		m["last_error_conns"] = []any{}
		m["ever_crash"] = false
		m["internet"] = true
		m["tm_ready"] = true
		m["default"] = false
		m["time"] = now.Unix()
		m["timestamp"] = now.UTC().Format("2006-01-02T15:04:05")
		m["uptime_str"] = uptimeStr(uptime)
		m["satisfaction_reason"] = 0
		if s.gatewayIP != "" {
			m["gateway_ip"] = s.gatewayIP
		}
		m["sys_stats"] = sysStats(s.snap)
		m["system-stats"] = systemStats(s.snap, uptime)
		if mtc := macTableCapability(s.snap); mtc != nil {
			m["mac_table_capability"] = mtc
		}
		if s.snap != nil && s.snap.System.HasTemperature {
			m["general_temperature"] = int(s.snap.System.TemperatureC + 0.5)
			m["has_temperature"] = true
		} else if s.snap != nil {
			m["has_temperature"] = false // no sensor (a VM host): said outright, as a sensorless device does
		}
		m["switch_caps"] = switchCaps(s.caps)
		if fm := sysFanMode(s.snap); fm != nil {
			m["sys_fan_mode"] = fm
		}
		pt := portTable(s.desc, s.snap, s.st.Provisioned["port_table"], s.prevHistory)
		m["port_table"] = pt
		// Device-level satisfaction (the Experience column): the mean of the
		// live ports' scores, as UniFi switches report it top-level.
		if sum, n := 0, 0; true {
			for _, e := range pt {
				if v, ok := e["satisfaction"].(int); ok {
					sum, n = sum+v, n+1
				}
			}
			if n > 0 {
				m["satisfaction"] = sum / n
			}
		}
		if s.snap != nil {
			s.prevHistory = make(map[int]portHistory, len(s.snap.Ports))
			for _, p := range s.snap.Ports {
				s.prevHistory[p.Index] = portHistory{At: s.snap.TakenAt, Counters: p.Counters, Health: p.Health}
			}
		}
		// Reachability, as UniFi switches report it: where the controller can
		// connect back to the device, its netmask and its gateway's MAC. The
		// controller uses these to place the device in a network.
		m["connect_request_ip"] = s.desc.IP
		m["connect_request_port"] = "22"
		if nm := netmaskFor(s.snap, s.desc.IP); nm != "" {
			m["netmask"] = nm
		}
		if s.snap != nil {
			gw := s.snap.System.GatewayMAC
			if gw == "" && s.gatewayIP != "" {
				gw = s.snap.System.ARP[s.gatewayIP]
			}
			if gw != "" {
				m["gateway_mac"] = gw
			}
		}
		if mac := serviceMAC(s.snap, s.desc.MAC); mac != "" {
			m["service_mac"] = mac
		}
		if s.snap != nil && len(s.snap.System.IPv6) > 0 {
			m["ipv6"] = s.snap.System.IPv6 // the management interface's, "<address>/<prefix>", as UniFi switches send them
		}
		m["displayable_version"] = displayableVersion(version)
		// lldp_table is always sent, empty when there is no neighbour: that
		// is what real devices do (a USP-PDU-Pro on 10.6.106 sends []), and
		// an absent key reads as a device that does not speak LLDP at all.
		lt := lldpTable(s.desc, s.snap)
		if lt == nil {
			lt = []map[string]any{}
		}
		m["lldp_table"] = lt
		for k, v := range deviceTables(s.desc, s.snap) {
			m[k] = v
		}
		for k, v := range upsTables(s.desc, s.snap, s.smartPowerCaps) {
			m[k] = v
		}
		if s.smartPowerCaps&SmartPowerCapNUTInfo != 0 {
			// The addresses of the NUT clients the bridge's server is
			// serving. The controller plants this key as [] on a device
			// claiming the capability; no real UPS inform carrying it has
			// been captured, so the value shape (a list of address strings)
			// mirrors the controller's own.
			ips := []string{}
			if s.nutClients != nil {
				ips = s.nutClients()
			}
			m["nut_client_ips"] = ips
		}
	}
	// Echo provisioned config the controller pushed via setstate, except
	// port_table, which is merged into the live table above.
	for k, v := range s.st.Provisioned {
		if k != "port_table" {
			m[k] = v
		}
	}
	b, err := json.Marshal(finite(m))
	if err != nil {
		return nil // unreachable: only JSON-safe values above
	}
	return b
}

// displayableVersion is the version as the UI names it, derived from the
// reported (wire) version: a four-group version drops its build number
// ("4.0.1.995" -> "4.0.1", the ECS Aggregation's pair); a shorter one
// ("4.26.14", "9.1.6", "202505") is already what it calls itself.
func displayableVersion(v string) string {
	parts := strings.Split(v, ".")
	if len(parts) != 4 {
		return v
	}
	for _, p := range parts {
		if _, err := strconv.Atoi(p); err != nil || p == "" {
			return v
		}
	}
	return strings.Join(parts[:3], ".")
}

// informResponse is the controller's reply. mgmt_cfg is newline-separated
// k=v text, not JSON.
type informResponse struct {
	Type       string `json:"_type"`
	Cmd        string `json:"cmd"`
	Key        string `json:"key"`
	URI        string `json:"uri"`
	Interval   int    `json:"interval"`
	MgmtCfg    string `json:"mgmt_cfg"`
	SystemCfg  string `json:"system_cfg"`
	Cfgversion string `json:"cfgversion"`
	Version    string `json:"version"`
	PortIdx    int    `json:"port_idx"`
	// Port is port-recovery's port number: the UI posts port_idx to
	// cmd/devmgr, but the device receives {"cmd":"port-recovery","port":17}
	// (Network 11.0.99, captured 2026-11-15).
	Port int `json:"port"`
	// OutletTable is relayctl's selection list: the controller names the
	// outlets to act on, carrying only their index. Captured from Network
	// 10.6.106 on 2026-09-21: {"cmd":"relayctl","outlet_table":[{"index":13}]}.
	// One variant of the command carries no list at all, so an absent
	// selection is valid rather than malformed.
	OutletTable []struct {
		Index int `json:"index"`
	} `json:"outlet_table"`
	// BlockedSTA is the clients the controller blocks (UniFi's client
	// Block), in every setparam it sends a switch: "" with none, one MAC as
	// lowercase colon-separated hex with one (Network 11.0.99, captured
	// 2026-11-12 to 2026-11-15 in the Arista's replies,
	// docs/feature-map.md §3). nil: the reply has no such field.
	BlockedSTA *string `json:"blocked_sta"`
	// MAC is block-sta's / unblock-sta's client: the UI's (or cmd/stamgr's)
	// Block sends {"_type":"cmd","cmd":"block-sta","mac":...} to every
	// switch at its next inform (Network 11.0.99, captured 2026-11-15).
	MAC string `json:"mac"`
}

// Our own Effect kinds, outside unifi-emu's range.
const (
	// EffectSystemCfg: the reply carried a system_cfg (Text = its cfgversion)
	// that now waits in State.Pending* for the controller side to apply.
	EffectSystemCfg inform.EffectKind = 100 + iota
	// EffectLocate: the controller asked the LEDs to blink (Text = "on"/"off");
	// the payload reports `locating` accordingly.
	EffectLocate
	// EffectPortCycle: bounce a port (Interval unused; Text = port_idx).
	EffectPortCycle
	// EffectOutletCycle: power-cycle outlets on a power device (Text =
	// comma-separated outlet indexes in the controller's numbering).
	EffectOutletCycle
	// EffectPortRecovery: re-enable a port the switch's own protection
	// holds down (Text = port_idx).
	EffectPortRecovery
	// EffectBlockedClients: the controller's blocked clients changed (Text
	// = the MACs, comma-separated, "" for none).
	EffectBlockedClients
	// EffectPersist: the state file could not be written (Text = why).
	EffectPersist
)

// Apply advances the session by one controller reply and returns what
// changed, using unifi-emu's Effect vocabulary. State is persisted when it
// changed. The key-rotation rule: a mgmt_cfg.authkey is adopted only while
// the device still holds the default key; set-adopt rotates unconditionally.
func (s *Session) Apply(now time.Time, body []byte) []inform.Effect {
	var r informResponse
	if err := json.Unmarshal(body, &r); err != nil {
		return []inform.Effect{{Kind: inform.EffectDecodeError, Text: err.Error()}}
	}
	s.mu.Lock()
	before := s.st.clone()
	var effects []inform.Effect
	switch r.Type {
	case "cmd":
		effects = s.applyCmd(now, r)
	case "setparam":
		effects = s.applySetparam(r)
	case "setstate":
		effects = s.applySetstate(body, r.Cfgversion)
	case "reboot":
		// The UI's Manage -> Restart arrives as a top-level reply of its own,
		// not as a cmd: {"_type":"reboot","reboot_type":"soft",...}
		// (observed 2026-10-27 on 10.6.106 for a usw device). Same effect as
		// the reboot cmd.
		effects = s.applyCmd(now, informResponse{Type: "cmd", Cmd: "reboot"})
	case "setdefault":
		// A Forget of a connected device arrives as a top-level reply of
		// its own, {"_type":"setdefault","server_time_in_utc":...}, not as
		// a cmd (captured 2026-11-16 on 11.0.99 from a forgotten lane
		// switch: controller-11.0.99/reply-setdefault.ndjson). Same effect
		// as the setdefault cmd.
		effects = s.applyCmd(now, informResponse{Type: "cmd", Cmd: "setdefault"})
	case "noop":
		if r.Interval > 0 {
			effects = []inform.Effect{{Kind: inform.EffectInterval, Interval: time.Duration(r.Interval) * time.Second}}
		}
	case "upgrade", "upgrade2":
		// Emulated: accept the target version, "reboot", and report it from
		// now on. The controller then sees an up-to-date device and stops
		// offering the upgrade. Persisted via State.Firmware.
		s.takeUpgrade(r.Version)
		s.bootTime = now
		effects = []inform.Effect{{Kind: inform.EffectUpgraded, Text: r.Version}}
	default:
		effects = []inform.Effect{{Kind: inform.EffectUnknownType, Text: r.Type}}
	}
	changed, unsaved := !s.st.equal(before), s.unsaved
	st := s.st.clone()
	s.mu.Unlock()

	if (changed || unsaved) && s.store != nil {
		err := s.store.Save(st)
		if err != nil {
			effects = append(effects, inform.Effect{Kind: EffectPersist, Text: err.Error()})
		}
		s.mu.Lock()
		s.unsaved = err != nil
		s.mu.Unlock()
	}
	return effects
}

func (s *Session) applyCmd(now time.Time, r informResponse) []inform.Effect {
	switch r.Cmd {
	case "set-adopt", "adopt":
		if r.Key != "" {
			if _, err := inform.ParseKey(r.Key); err != nil {
				// Stored, it would end every inform from here on.
				return []inform.Effect{{Kind: inform.EffectUnknownCmd, Text: r.Cmd + " with a key that is none (kept the old one)"}}
			}
			s.st.Key = r.Key
		}
		if r.URI != "" {
			s.st.InformURL = r.URI
		}
		s.st.Adopted = true
		return []inform.Effect{{Kind: inform.EffectAdoptingViaSetAdopt, Text: r.URI}}
	case "setdefault":
		s.st.Adopted = false
		s.st.Key = inform.DefaultKey
		s.st.CfgVersion = "0"
		s.st.UseAESGCM = false
		s.st.Provisioned = nil
		// The controller's config goes with the adoption: a forgotten
		// device keeps what it runs, and no longer holds itself to a push
		// from a controller that has dropped it (the loop reconciles the
		// applied push every cycle). The next adoption's first push is a
		// first push again.
		s.st.SystemCfg, s.st.PendingSystemCfg, s.st.PendingCfgVersion = "", "", ""
		s.st.AppliedLayout = nil
		s.st.DHCPPending = false
		if s.st.ConfiguredURL != "" {
			s.st.InformURL = s.st.ConfiguredURL
		}
		return []inform.Effect{{Kind: inform.EffectFactoryReset}}
	case "reboot":
		s.bootTime = now
		return []inform.Effect{{Kind: inform.EffectRebooted}}
	case "locate", "set-locate": // "set-locate" is what Network 10.6 sends (captured 2026-09-20)
		s.locating = true
		return []inform.Effect{{Kind: EffectLocate, Text: "on"}}
	case "unlocate", "unset-locate":
		s.locating = false
		return []inform.Effect{{Kind: EffectLocate, Text: "off"}}
	case "power-cycle", "port-cycle", "port_cycle":
		// The controller's port power cycle. Network 10.6 only issues it for a
		// PoE port that is powering a device (cmd/devmgr power-cycle answers
		// api.err.InvalidTargetPort for any other port, and the UI offers
		// "Power Cycle" only there), so a switch without PoE never receives it
		// and the device-side name has not been captured; "power-cycle" is the
		// API's name, the others are kept for older spellings.
		return []inform.Effect{{Kind: EffectPortCycle, Text: strconv.Itoa(r.PortIdx)}}
	case "port-recovery":
		// The UI's Re-enable, offered on a port whose alert is BPDU guard or
		// loop protection (BPDU_GUARD_TRIGGERED,
		// NETWORK_LOOP_DETECTED_BY_KEEPALIVE): cmd/devmgr port-recovery with
		// the port's port_idx; the device's command carries it as "port"
		// (docs/drivers/sonic.md §11.28).
		idx := r.Port
		if idx == 0 {
			idx = r.PortIdx
		}
		return []inform.Effect{{Kind: EffectPortRecovery, Text: strconv.Itoa(idx)}}
	case "relayctl":
		// The UI's per-outlet Power Cycle. The controller picks the outlets and
		// sends them as a selection list; the device is expected to open and
		// close each relay itself. Switching an outlet on or off is NOT this
		// command -- that arrives as system_cfg outlet.<n>.relay_state lines.
		idx := make([]string, 0, len(r.OutletTable))
		for _, o := range r.OutletTable {
			idx = append(idx, strconv.Itoa(o.Index))
		}
		return []inform.Effect{{Kind: EffectOutletCycle, Text: strings.Join(idx, ",")}}
	case "upgrade", "upgrade2":
		s.takeUpgrade(r.Version)
		s.bootTime = now
		return []inform.Effect{{Kind: inform.EffectUpgraded, Text: r.Version}}
	case "block-sta", "unblock-sta":
		// The Block's fast path: the list changes at once, ahead of the next
		// setparam's blocked_sta (which follows within a few informs and
		// stays the authority). Only onto a known list: before a setparam
		// has said which clients are blocked, one Block is not the list.
		hw, err := net.ParseMAC(r.MAC)
		if err != nil || len(hw) != 6 || !s.st.BlockedSTAKnown {
			return nil
		}
		mac := hw.String()
		var macs []string
		for _, m := range s.st.BlockedSTA {
			if m != mac {
				macs = append(macs, m)
			}
		}
		if r.Cmd == "block-sta" {
			macs = append(macs, mac)
			sort.Strings(macs)
		}
		if equalStrings(macs, s.st.BlockedSTA) {
			return nil
		}
		s.st.BlockedSTA = macs
		return []inform.Effect{{Kind: EffectBlockedClients, Text: strings.Join(macs, ",")}}
	default:
		return []inform.Effect{{Kind: inform.EffectUnknownCmd, Text: r.Cmd}}
	}
}

func (s *Session) applySetparam(r informResponse) []inform.Effect {
	effects := []inform.Effect{{Kind: inform.EffectMgmtCfg, Text: r.MgmtCfg}}
	var cfgvers, authkey, useAESGCM string
	for _, line := range strings.Split(r.MgmtCfg, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "cfgversion":
			cfgvers = v
		case "authkey":
			authkey = v
		case "use_aes_gcm":
			useAESGCM = v
		}
	}
	switch {
	case r.SystemCfg != "":
		// A config push. Do not claim its cfgversion until it is applied.
		v := r.Cfgversion
		if v == "" {
			v = cfgvers
		}
		s.st.PendingCfgVersion = v
		s.st.PendingSystemCfg = r.SystemCfg
		effects = append(effects, inform.Effect{Kind: EffectSystemCfg, Text: v})
	case cfgvers != "":
		s.st.CfgVersion = cfgvers
	}
	if _, err := inform.ParseKey(authkey); err == nil && authkey != inform.DefaultKey && s.st.Key == inform.DefaultKey {
		s.st.Key = authkey
		s.st.Adopted = true
		effects = append(effects, inform.Effect{Kind: inform.EffectAdoptingViaMgmtCfg})
	}
	if useAESGCM != "" {
		if enabled, err := strconv.ParseBool(useAESGCM); err == nil {
			s.st.UseAESGCM = enabled
		}
	}
	if r.BlockedSTA != nil {
		macs := ParseBlockedSTA(*r.BlockedSTA)
		if !s.st.BlockedSTAKnown || !equalStrings(macs, s.st.BlockedSTA) {
			s.st.BlockedSTA, s.st.BlockedSTAKnown = macs, true
			effects = append(effects, inform.Effect{Kind: EffectBlockedClients, Text: strings.Join(macs, ",")})
		}
	}
	return effects
}

// ParseBlockedSTA reads a setparam's blocked_sta: the MACs of the clients
// the controller blocks, lowercase, sorted, without duplicates. Captured on
// Network 11.0.99 (docs/feature-map.md §3): "" for none, one MAC as
// lowercase colon-separated hex, two joined by a newline, the newer Block
// first, which was also their sorted order (as upstream unifi-emu's PROTOCOL.md calls the field: newline-separated
// text). Commas and other whitespace separate too. A token that is not a
// MAC is dropped.
func ParseBlockedSTA(v string) []string {
	seen := map[string]bool{}
	var out []string
	for _, tok := range strings.FieldsFunc(v, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n' || r == '\r'
	}) {
		hw, err := net.ParseMAC(tok)
		if err != nil || len(hw) != 6 {
			continue
		}
		m := hw.String()
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// BlockedClients are the clients the controller blocks, as its last
// setparam said; known false until a setparam has carried blocked_sta
// (persisted, so a restart keeps the list until the next one).
func (s *Session) BlockedClients() (macs []string, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.st.BlockedSTA...), s.st.BlockedSTAKnown
}

func (s *Session) applySetstate(body []byte, cfgversion string) []inform.Effect {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(body, &raw); err != nil {
		return []inform.Effect{{Kind: inform.EffectDecodeError, Text: err.Error()}}
	}
	if cfgversion != "" {
		s.st.CfgVersion = cfgversion
	}
	if s.st.Provisioned == nil {
		s.st.Provisioned = map[string]json.RawMessage{}
	}
	var keys []string
	for k, v := range raw {
		if strings.HasPrefix(k, "_") || k == "cfgversion" {
			continue
		}
		s.st.Provisioned[k] = v
		keys = append(keys, k)
	}
	// Reported as an "unknown cmd"-style effect so the loop logs it: every
	// setstate is potential phase 1 input and must be visible.
	return []inform.Effect{{Kind: inform.EffectUnknownCmd, Text: "setstate keys: " + strings.Join(keys, ",")}}
}

// anonID is the device's stable anonymous id, derived from its MAC (a real
// device generates and keeps one; ours must not change between restarts).
//
// The salt still carries the project's old name. It is not a label: it is the
// input to an id already reported to the controller for every adopted device,
// and changing the string changes that id. It stays as it is.
func anonID(mac string) string {
	h := sha1.Sum([]byte("switch-to-unifi anon " + strings.ToLower(mac)))
	h[6] = (h[6] & 0x0f) | 0x50 // version 5 shape
	h[8] = (h[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", h[0:4], h[4:6], h[6:8], h[8:10], h[10:16])
}

// hashID is the device's hash_id: 16 hex digits, as every real device's is.
// Until 2026-11-13 it went out as anonID's first 16 characters, dashes
// included, and the controller kept none: it held a hash_id for every
// connected real switch and for no bridged device (10.6.109 and 11.0.97),
// while keeping the anon_id and guid beside it (docs/wire-shapes.md §8).
func hashID(mac string) string {
	return strings.ReplaceAll(anonID("hash "+mac), "-", "")[:16]
}

// SetGatewayIP sets the gateway/controller address reported as gateway_ip.
func (s *Session) SetGatewayIP(ip string) { s.mu.Lock(); s.gatewayIP = ip; s.mu.Unlock() }

// SetIP changes the device address the informs report (`ip`,
// `connect_request_ip`, and the `if_table` entry and netmask derived from
// it), after the device's address moved under the bridge.
func (s *Session) SetIP(ip string) { s.mu.Lock(); s.desc.IP = ip; s.mu.Unlock() }

// IP is the device address the informs report.
func (s *Session) IP() string { s.mu.Lock(); defer s.mu.Unlock(); return s.desc.IP }

// uptimeStr renders seconds the way UniFi devices do ("21h25m23s").
func uptimeStr(secs int64) string {
	d := secs / 86400
	h := (secs % 86400) / 3600
	mi := (secs % 3600) / 60
	sec := secs % 60
	if d > 0 {
		return fmt.Sprintf("%dd%dh%dm%ds", d, h, mi, sec)
	}
	return fmt.Sprintf("%dh%dm%ds", h, mi, sec)
}
