package device

import (
	"encoding/json"
	"fmt"
	"math"
	"net"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/jamesbraid/unifi-emu/inform"
)

func macHeader(mac string) [6]byte {
	var out [6]byte
	if hw, err := net.ParseMAC(mac); err == nil && len(hw) == 6 {
		copy(out[:], hw)
	}
	return out
}

// portTable renders one entry per port in the model profile. Live values
// come from the snapshot's port with the same index; a profile port with no
// live counterpart (the claimed model has more ports than the switch) is
// reported down. Config the controller pushed for the port via setstate
// (name, portconf_id, ...) is used as the base so the controller sees its own
// provisioning echoed, with live status fields written over it.
//
// Field set = unifi-emu's minimum-to-adopt ∪ wvengen's switch-view fields.
// portHistory is what the session remembers per port from the previous
// inform: the time and counters the byte rates are computed from, and the
// port's protection drop counters, whose growth sets anomalies bits.
type portHistory struct {
	At       time.Time
	Counters devicemodel.Counters
	Health   devicemodel.PortHealth
}

// protectionDrop is one of a port's protection drop counters and the
// anomalies bit its growth sets.
type protectionDrop struct {
	n   uint64
	bit int
}

func protectionDrops(h devicemodel.PortHealth) [7]protectionDrop {
	return [7]protectionDrop{
		{h.StormDropsBroadcast, portAnomalyBroadcastStorm},
		{h.StormDropsMulticast, portAnomalyMulticastStorm},
		{h.StormDropsUnicast, portAnomalyUnicastStorm},
		{h.DHCPRateDrops, portAnomalyDHCPRate},
		{h.RogueDHCPDrops, portAnomalyRogueDHCP},
		{h.MACLockingDrops, portAnomalyMACLocking},
		{h.Dot1XFailures, portAnomalyDot1X},
	}
}

// portAnomalies derives a port's `anomalies` bits plus its satisfaction
// score and reason from neutral port state.
//
// `anomalies` is what the switch itself detected, in the controller's table
// for that field (caps.go): a bit is set only for a condition a driver really
// saw -- a port held down by loop protection, or one of the port's own
// protection drop counters (storm control per traffic type, the DHCP rate
// limit, DHCP guarding, the MAC filter) or its failed 802.1X attempts grown
// since the previous inform, up or down. No
// previous sample (the first inform after a start) or a counter that went
// down (a reset) sets nothing. Link flaps, STP changes, optic faults, and
// interface errors and drops are not anomalies bits: the controller derives its own alerts for those
// from the raw port fields (link_down_count, sfp_*), and holds its result in
// custom_anomalies, which the bridge does not send.
//
// Satisfaction mirrors what this controller's own switches report (captured
// 2026-09-19 across 30 switches): 100, minus 10 with reason bit 1 when the
// port has ever dropped packets, minus 15 with reason bit 2 when it has ever
// counted errors. An uplink negotiated below its top speed costs a further
// 10 (our own rule; no UniFi sample had one).
// protectionHold is the anomalies bit for a port its own protection shut
// down: the cause a driver names in Port.Fault (devicemodel: the causes a
// Fault may carry). A UniFi switch reports these conditions the same way, as
// the cause it disabled the port for; a fault with no such cause sets nothing.
func protectionHold(fault string) int {
	f := strings.ToLower(fault)
	for _, c := range []struct {
		cause string
		bit   int
	}{
		{"storm-broadcast", portAnomalyBroadcastStorm},
		{"storm-multicast", portAnomalyMulticastStorm},
		{"storm-unicast", portAnomalyUnicastStorm},
		{"dhcp-rate-limit", portAnomalyDHCPRate},
		{"dot1x", portAnomalyDot1X},
		{"mac-locking", portAnomalyMACLocking},
		{"loop-protect", portAnomalyLoopProtection},
		{"loopprotect", portAnomalyLoopProtection},
		{"denial-of-service", portAnomalyDoS},
	} {
		if strings.Contains(f, c.cause) {
			return c.bit
		}
	}
	return 0
}

// errorDisabled is a held port's error_disabled_reason bit: the cause a
// driver names in Port.Fault for a port its loop protection (keepalive) or
// BPDU guard shut down; 0 for any other fault or none.
func errorDisabled(fault string) int {
	f := strings.ToLower(fault)
	switch {
	case !strings.HasPrefix(f, "errdisabled"):
		return 0
	case strings.Contains(f, "bpduguard"), strings.Contains(f, "bpdu-guard"):
		return errDisabledBPDUGuard
	case strings.Contains(f, "loop-protect"), strings.Contains(f, "loopprotect"):
		return errDisabledLoopProtection
	}
	return 0
}

func portAnomalies(p devicemodel.Port, isUplink bool, prev *portHistory) (bits int, satisfaction int, reason int) {
	bits |= protectionHold(p.Fault)
	if prev != nil {
		was := protectionDrops(prev.Health)
		for i, c := range protectionDrops(p.Health) {
			if c.n > was[i].n {
				bits |= c.bit
			}
		}
	}
	if !p.Up {
		return bits, 100, 0 // real switches report a down port as fully satisfied
	}
	satisfaction = 100
	if isUplink && len(p.SpeedCaps) > 0 && p.SpeedMbps > 0 && p.SpeedMbps < p.SpeedCaps[len(p.SpeedCaps)-1] {
		satisfaction -= 10
	}
	if p.Counters.RxDropped+p.Counters.TxDropped > 0 {
		satisfaction -= 10
		reason |= 1
	}
	if p.Counters.RxErrors+p.Counters.TxErrors > 0 || (p.Health.HasFECCounters && p.Health.FECUncorrected > 0) {
		satisfaction -= 15
		reason |= 2
	}
	if satisfaction < 0 {
		satisfaction = 0
	}
	return bits, satisfaction, reason
}

func portTable(desc inform.Descriptor, snap *devicemodel.Snapshot, provisioned json.RawMessage, prev map[int]portHistory) []map[string]any {
	live := map[int]devicemodel.Port{}
	if snap != nil {
		for _, p := range snap.Ports {
			live[p.Index] = p
		}
	}
	pushed := map[int]map[string]any{}
	if len(provisioned) > 0 {
		var entries []map[string]any
		if json.Unmarshal(provisioned, &entries) == nil {
			for _, e := range entries {
				if idx, ok := e["port_idx"].(float64); ok {
					pushed[int(idx)] = e
				}
			}
		}
	}

	lags := lagGroups(snap)

	table := make([]map[string]any, 0, len(desc.Ports))
	for _, pp := range desc.Ports {
		e := map[string]any{}
		for k, v := range pushed[pp.PortIdx] {
			e[k] = v
		}
		e["ifname"] = pp.IfName
		if p, ok := live[pp.PortIdx]; ok && p.IfName != "" {
			// The vendor interface name, which is also what the switch puts in
			// its LLDP port ID; a parent's LLDP view of us names this port.
			e["ifname"] = p.IfName
		}
		e["port_idx"] = pp.PortIdx
		e["media"] = pp.Media
		if p, ok := live[pp.PortIdx]; ok {
			if m := unifiMedia(p.Media); m != "" {
				e["media"] = m // the port's real medium beats the claimed model's profile
			}
		}
		e["poe_caps"] = pp.PoECaps
		e["port_poe"] = false
		e["is_uplink"] = pp.IsUplink
		if p, ok := live[pp.PortIdx]; ok {
			var ph *portHistory
			if h, ok := prev[pp.PortIdx]; ok {
				ph = &h
			}
			bits, sat, reason := portAnomalies(p, pp.IsUplink, ph)
			e["anomalies"] = bits
			// A port the switch's own loop protection or BPDU guard shut
			// down: the controller raises its "disabled by Loop
			// Protection" and BPDU-guard alerts from these two fields
			// (caps.go, errorDisabled), not from anomalies.
			if why := errorDisabled(p.Fault); why != 0 {
				e["error_disabled"] = true
				e["error_disabled_reason"] = why
			}
			// No custom_anomalies: the controller computes that field per
			// port from the raw fields and stores it itself (caps.go).
			if sat >= 0 {
				e["satisfaction"] = sat
				e["satisfaction_reason"] = reason
			}
			// Byte rates since the previous inform (bytes/s), as real switches send.
			rx, tx := 0.0, 0.0
			if ph != nil && !ph.At.IsZero() {
				if secs := snap.TakenAt.Sub(ph.At).Seconds(); secs > 0 {
					rx = float64(p.Counters.RxBytes-ph.Counters.RxBytes) / secs
					tx = float64(p.Counters.TxBytes-ph.Counters.TxBytes) / secs
					if p.Counters.RxBytes < ph.Counters.RxBytes || p.Counters.TxBytes < ph.Counters.TxBytes {
						rx, tx = 0, 0 // counters reset
					}
				}
			}
			e["rx_bytes-r"], e["tx_bytes-r"], e["bytes-r"] = rx, tx, rx+tx
		}
		if _, hasName := e["name"]; !hasName {
			// A UniFi switch reports its physical port label here — the same
			// string it advertises as its LLDP port ID ("Port 13"). Ours is the
			// vendor interface name, which is also our LLDP port ID.
			e["name"] = pp.Name
			if p, ok := live[pp.PortIdx]; ok && p.IfName != "" {
				e["name"] = p.IfName
			}
		}

		p, ok := live[pp.PortIdx]
		if !ok {
			e["enable"] = false
			e["up"] = false
			e["speed"] = 0
			e["full_duplex"] = false
			e["stp_state"] = "disabled"
			for _, k := range []string{"rx_bytes", "tx_bytes", "rx_packets", "tx_packets", "rx_errors", "tx_errors", "rx_dropped", "tx_dropped"} {
				e[k] = 0
			}
			table = append(table, e)
			continue
		}
		if snap != nil && p.Description != "" {
			e["name"] = p.Description
		}
		e["enable"] = p.Enabled
		e["up"] = p.Up
		e["speed"] = p.SpeedMbps
		e["full_duplex"] = p.FullDuplex
		e["rx_bytes"] = p.Counters.RxBytes
		e["tx_bytes"] = p.Counters.TxBytes
		e["rx_packets"] = p.Counters.RxPackets
		e["tx_packets"] = p.Counters.TxPackets
		e["rx_errors"] = p.Counters.RxErrors
		e["tx_errors"] = p.Counters.TxErrors
		e["rx_dropped"] = p.Counters.RxDropped
		e["tx_dropped"] = p.Counters.TxDropped
		if p.MTU > 0 {
			e["mtu"] = p.MTU
		}
		switch {
		case p.STPState != "":
			e["stp_state"] = p.STPState
		case p.Up:
			e["stp_state"] = "forwarding"
		default:
			e["stp_state"] = "disabled"
		}
		e["rx_multicast"] = p.Counters.RxMulticast
		e["rx_broadcast"] = p.Counters.RxBroadcast
		e["tx_multicast"] = p.Counters.TxMulticast
		e["tx_broadcast"] = p.Counters.TxBroadcast
		e["autoneg"] = p.AutoNeg
		e["flowctrl_rx"] = p.FlowCtrlRx
		e["flowctrl_tx"] = p.FlowCtrlTx
		e["jumbo"] = p.MTU > 1518
		e["stp_pathcost"] = p.STPPathCost // 0 on a down port, as real switches send
		if p.LAG != "" {
			e["op_mode"] = "aggregate"
			e["aggregated_by"] = true
		} else {
			if _, ok := e["op_mode"]; !ok {
				e["op_mode"] = "switch"
			}
			e["aggregated_by"] = false
		}
		lagFields(e, p, lags[p.LAG])
		if p.FEC != devicemodel.FECUnknown {
			// Real informs carry `fec` in the 802.3 clause vocabulary; the
			// controller stores fec_mode only when the device sends it too
			// (verified 2026-09-20), so send both.
			e["fec_mode"] = string(p.FEC)
			switch p.FEC {
			case devicemodel.FECRS:
				e["fec"] = "cl-91"
			case devicemodel.FECFC:
				e["fec"] = "cl-74"
			}
		}
		if sc := speedCaps(p); sc != 0 {
			e["speed_caps"] = sc
		}
		if p.Media != devicemodel.MediaUnknown && !isCopper(p.Media) {
			e["sfp_found"] = p.Present
			// Real switches send the optic identity keys on every optical
			// port, empty when no module answers (captured on the ECS
			// Aggregation: an empty cage has sfp_vendor "").
			for _, k := range []string{"sfp_vendor", "sfp_part", "sfp_serial", "sfp_compliance", "sfp_rev"} {
				e[k] = ""
			}
			if o := p.Optic; o != nil {
				e["sfp_vendor"] = o.Vendor
				e["sfp_part"] = o.Part
				e["sfp_serial"] = o.Serial
				e["sfp_compliance"] = o.MediaType
				if r := []rune(o.MediaType); len(r) > 32 { // where a real switch cuts it (docs/wire-shapes.md §8)
					e["sfp_compliance"] = string(r[:32])
				}
				e["sfp_rev"] = o.Revision
				if o.HasDOM {
					// Strings, as real switches send them: the ECS
					// Aggregation's inform (controller-10.6.109) has three
					// decimals for temperature, voltage and bias current
					// ("42.000", "3.000", "6.000") and two for the powers
					// ("-1.64"). As numbers the controller's typed store
					// would hold a value no real device sends
					// (docs/wire-shapes.md §2, finding 1).
					e["sfp_temperature"] = opticReading(o.TempC, 3)
					e["sfp_voltage"] = opticReading(o.VoltageV, 3)
					e["sfp_current"] = opticReading(o.TxBiasMA, 3)
					e["sfp_txpower"] = opticReading(o.TxPowerDBm, 2)
					e["sfp_rxpower"] = opticReading(o.RxPowerDBm, 2)
				}
			}
		}
		e["mac_table"] = macEntries(p.MACs, false, snap.TakenAt) // [] when empty, as real switches send
		// Counters and flags UniFi switches report per port.
		e["mac_table_count"] = len(p.MACs)
		e["link_down_count"] = p.Health.LinkChanges / 2 // transitions from a link that started down; UniFi counts drops
		e["stp_state_change_count"] = []map[string]any{{"change_count": p.Health.STPChanges, "mst": 0}}
		if p.STPRole != "" {
			e["stp_role"] = p.STPRole
		} else if !p.Up {
			e["stp_role"] = "disabled"
		}
		e["dot1x_mode"], e["dot1x_status"] = dot1xReport(p)
		if p.Media != devicemodel.MediaUnknown && !isCopper(p.Media) && p.Present {
			e["sfp_rxfault"] = p.Health.OpticRxAlarm // real switches send the fault bits only with an optic seated
			e["sfp_txfault"] = p.Health.OpticTxAlarm
		}
		// Per-port settings a UniFi switch echoes from its own config; the
		// bridge applies these from system_cfg, so report the applied state
		// (or the only state the switch has, for knobs it cannot change).
		setDefault := func(k string, v any) {
			if _, ok := e[k]; !ok {
				e[k] = v
			}
		}
		setDefault("stp_port_mode", !p.STPEdge)
		setDefault("stp_edge_port", p.STPEdge || p.STPOperEdge)
		setDefault("lldpmed_enabled", !p.LLDPMEDOff)
		setDefault("port_keepalive_enabled", false)
		setDefault("isolation", p.Isolated)
		setDefault("egress_rate_limit_kbps_enabled", p.EgressKbps > 0)
		if p.EgressKbps > 0 {
			setDefault("egress_rate_limit_kbps", p.EgressKbps)
		}
		setDefault("port_security_enabled", p.PortSecurity)
		macs := p.AllowedMACs
		if macs == nil {
			macs = []string{}
		}
		setDefault("port_security_mac_address", macs)
		setDefault("locating", false)
		table = append(table, e)
	}
	return table
}

// lagGroups maps each aggregate to its member ports, lowest index first.
func lagGroups(snap *devicemodel.Snapshot) map[string][]devicemodel.Port {
	out := map[string][]devicemodel.Port{}
	if snap == nil {
		return out
	}
	for _, p := range snap.Ports {
		if p.LAG != "" {
			out[p.LAG] = append(out[p.LAG], p)
		}
	}
	for _, m := range out {
		sort.Slice(m, func(i, j int) bool { return m[i].Index < m[j].Index })
	}
	return out
}

// lagFields are an aggregate member's keys as UniFi's own SONiC switch
// sends them (the ECS Aggregation's inform, controller-10.6.109): every
// member says lag_member; the lowest member carries the aggregate --
// aggregate_num_ports, lacp_state (each member's port, speed and whether it
// is bundled), the LACP partner's system id, and an empty
// service_mac_table (on every aggregate's head in both ECS captures; what
// would fill it is not known). lacp_state goes out only when the driver
// reads LACP state, the partner only when one answered.
func lagFields(e map[string]any, p devicemodel.Port, members []devicemodel.Port) {
	if p.LAG == "" || len(members) == 0 {
		return
	}
	e["lag_member"] = true
	if members[0].Index != p.Index {
		return
	}
	e["aggregate_num_ports"] = len(members)
	e["service_mac_table"] = []map[string]any{}
	var states []map[string]any
	partner := ""
	for _, m := range members {
		if m.LACP != nil && partner == "" {
			partner = m.LACP.PartnerSystem
		}
		states = append(states, map[string]any{"active": m.LACP != nil && m.LACP.Active, "member_port": m.Index, "speed": m.SpeedMbps})
	}
	for _, m := range members {
		if m.LACP != nil {
			e["lacp_state"] = states
			break
		}
	}
	if partner != "" {
		e["partner_system_id"] = partner
	}
}

// finite puts 0 for every number in a payload that JSON has no form for (a
// sensor read as "nan"): one of them would keep the whole payload from being
// written, and the device would be offline until the value is gone.
func finite(v any) any {
	switch x := v.(type) {
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0.0
		}
	case map[string]any:
		for k, e := range x {
			x[k] = finite(e)
		}
	case []map[string]any:
		for _, e := range x {
			finite(e)
		}
	case []any:
		for i, e := range x {
			x[i] = finite(e)
		}
	}
	return v
}

func round1(f float64) float64 { return float64(int(f*10+0.5)) / 10 }
func round2(f float64) float64 { return float64(int(f*100+0.5)) / 100 }

// noLightDBm stands for a receive power of zero, which is minus infinity in
// dBm (xcvrd prints "-inf"). -40 is what 0.1 uW reads as, the smallest step
// of an SFF-8636 module's power reading.
const noLightDBm = -40

// opticReading formats an optic's DOM reading as the ECS sends it: fixed
// decimals, never "-0.00" for a value that rounds to zero.
func opticReading(f float64, decimals int) string {
	if math.IsInf(f, -1) {
		f = noLightDBm // a power of none, in the only form that is a number
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		f = 0
	}
	s := strconv.FormatFloat(f, 'f', decimals, 64)
	if strings.Trim(s, "-0.") == "" {
		s = strings.TrimPrefix(s, "-")
	}
	return s
}

// macEntries renders learned addresses as a UniFi switch does: uptime =
// whole seconds since the address was learned on the port (LearnedAt), age
// = since a frame from it was last seen (LastSeen); an unknown time is 0,
// neither is negative, and age is never more than uptime -- every entry of
// the real informs holds uptime >= age (docs/mac-table-times.md §2). The
// per-port and the top-level tables render the same pair for an entry.
// withPort adds port_idx for the top-level table.
func macEntries(macs []devicemodel.MACEntry, withPort bool, now time.Time) []map[string]any {
	out := make([]map[string]any, 0, len(macs))
	for _, m := range macs {
		uptime, age := secondsSince(now, m.LearnedAt), secondsSince(now, m.LastSeen)
		if age > uptime {
			age = uptime
		}
		e := map[string]any{"mac": m.MAC, "vlan": m.VLAN, "age": age, "uptime": uptime}
		if withPort {
			e["port_idx"] = m.PortIndex
		}
		out = append(out, e)
	}
	return out
}

// secondsSince is now minus t in whole seconds; 0 for a zero or future t.
func secondsSince(now, t time.Time) int {
	if t.IsZero() {
		return 0
	}
	if s := int(now.Sub(t).Seconds()); s > 0 {
		return s
	}
	return 0
}

// stpPriorityWire is the bridge priority as the claimed model reports it.
// UniFi's SONiC switches (the ECS line) send its step, priority/4096: the
// ECS Aggregation sends 1 at 4096 (inform-ecs-aggregation-uswf066.json) and
// 2 at 8192 (its inform of 2026-10-31); the ECS Core shares that firmware.
// The other switches send the priority itself (the USW-XG16: 32768).
func stpPriorityWire(model string, priority int) int {
	switch model {
	case "USWF066", "USWF07D":
		return priority / 4096
	}
	return priority
}

// deviceTables renders the switch-level fields derived from the snapshot.
func deviceTables(desc inform.Descriptor, snap *devicemodel.Snapshot) map[string]any {
	m := map[string]any{}
	if snap == nil {
		return m
	}
	sys := snap.System
	if sys.STPMode != "" {
		m["stp_version"] = sys.STPMode
	}
	if sys.STPPriority > 0 {
		m["stp_priority"] = stpPriorityWire(desc.Model, sys.STPPriority) // a number, as real switches send it
	}
	if sys.STPRoot != "" {
		m["root_switch"] = sys.STPRoot // what UniFi switches report; the topology's STP root marker
	}
	m["sys_error_caps"] = SysErrorCaps
	m["overheating"] = sys.Overheating
	fanOK, psuOK := true, true
	// fan_table / psu_table use the keys real UniFi switches report (captured
	// from a USW-Aggregation-Pro on 10.6): the UI shows a supply as "Not
	// Installed" unless `present` is true, and reads `power`/`power_capacity`.
	// A device with no fans says so, as a fanless switch does (a container
	// host in a VM has no sensors at all); one with fans lists them.
	if len(sys.Fans) == 0 {
		m["has_fan"] = false
	}
	if len(sys.Fans) > 0 {
		m["has_fan"] = true
		level := 0
		fans := make([]map[string]any, 0, len(sys.Fans))
		for i, f := range sys.Fans {
			if f.SpeedPct > level {
				level = f.SpeedPct
			}
			fanOK = fanOK && f.OK
			target := f.TargetPct
			if target == 0 {
				target = f.SpeedPct
			}
			e := map[string]any{"index": i + 1, "label": f.Label, "present": !f.Missing, "status": f.OK,
				"speed": f.SpeedPct, "target_speed": target, "critical_state": 0, "emergency": false}
			if f.Direction != "" {
				e["direction"] = f.Direction // "intake"/"exhaust", SONiC's words, which the ECS Aggregation sends as they are
			}
			fans = append(fans, e)
		}
		m["fan_level"] = level
		m["fan_ok"] = fanOK
		m["fan_table"] = fans
	}
	if len(sys.PSUs) > 0 {
		var outW float64
		psus := make([]map[string]any, 0, len(sys.PSUs))
		for i, p := range sys.PSUs {
			// The ECS Aggregation reports what a supply draws from the feed
			// (its PSU_INFO power is the chip's input power); a supply that
			// reports only its output gives that.
			w := p.OutputW
			if p.InputW > 0 {
				w = p.InputW
			}
			outW += w
			psuOK = psuOK && (!p.Present || p.OK) // an empty slot is not a fault
			idx := i + 1
			if n, err := strconv.Atoi(p.Slot); err == nil {
				idx = n
			}
			caps := 0
			if p.HotSwap {
				caps |= psuCapHotSwappable
			}
			// The ECS's row, key for key, but psu_type (an unnamed
			// vocabulary: 131072 on its 550 W supply). datecode, revision and
			// the input-voltage range are what the ECS sends with no value.
			e := map[string]any{"psu_idx": idx, "label": "Psu" + strconv.Itoa(idx), "present": p.Present, "online": p.OK,
				"power": round1(w), "watt": round1(w), "power_capacity": p.CapacityW, "maxwatt": p.CapacityW,
				"part_no": p.Model, "serial_no": p.Serial, "psu_stat": "", "psu_caps": caps, "psu_eeprom_valid": p.Model != "" || p.Serial != "",
				"revision": 0, "datecode": "", "invol_type": "", "max_invol": 0, "min_invol": 0}
			if len(p.TempsC) > 0 {
				temps := map[string]any{}
				for j, t := range p.TempsC {
					temps[strconv.Itoa(j)] = t
				}
				e["temp"] = temps
			}
			if len(p.FanRPM) > 0 {
				fan := map[string]any{}
				for j, r := range p.FanRPM {
					fan[strconv.Itoa(j)] = r
				}
				e["fan"] = fan // RPM, as the ECS sends its supply's fan
			}
			psus = append(psus, e)
		}
		// UniFi's own non-PoE SONiC switch sends its supplies' summed draw
		// here (116 beside 54.4 + 62.3 W; a PoE switch sends its budget),
		// not their capacity.
		m["total_max_power"] = int(outW)
		m["power_consumption"] = round1(outW)
		m["psu_table"] = psus
	}
	// sys_error: the fault bits currently raised (same vocabulary as the claim).
	sysErr := 0
	if sys.Overheating {
		sysErr |= sysErrOverheating
	}
	if !fanOK {
		sysErr |= sysErrFanIssue
	}
	if !psuOK {
		sysErr |= sysErrPSUIssue
	}
	m["sys_error"] = sysErr
	jumbo, flow := false, false
	for _, p := range snap.Ports {
		jumbo = jumbo || p.MTU > 1518
		flow = flow || p.FlowCtrlRx || p.FlowCtrlTx
	}
	m["jumboframe_enabled"] = jumbo
	m["flowctrl_enabled"] = flow
	m["dot1x_portctrl_enabled"] = false

	var live []devicemodel.MACEntry
	for _, e := range snap.MACTable {
		if e.PortIndex > 0 {
			live = append(live, e)
		}
	}
	m["mac_table"] = macEntries(live, true, snap.TakenAt)

	if up := snap.UplinkPort(); up > 0 {
		for _, p := range snap.Ports {
			if p.Index != up {
				continue
			}
			// A UniFi switch reports `uplink` as the NAME of its management
			// interface in if_table (a string, "eth0"), never as an object;
			// the controller composes the uplink record from that interface,
			// port_table[].is_uplink and LLDP. (Seen in real informs, 2026-09-20.)
			m["uplink"] = "eth0"
			m["if_table"] = []map[string]any{{
				"name": "eth0", "mac": desc.MAC, "ip": desc.IP, "netmask": netmaskFor(snap, desc.IP), "num_port": len(desc.Ports),
				"up": p.Up, "speed": p.SpeedMbps, "full_duplex": p.FullDuplex,
				"rx_bytes": p.Counters.RxBytes, "tx_bytes": p.Counters.TxBytes,
				"rx_packets": p.Counters.RxPackets, "tx_packets": p.Counters.TxPackets,
				"rx_errors": p.Counters.RxErrors, "tx_errors": p.Counters.TxErrors,
				"rx_dropped": p.Counters.RxDropped, "tx_dropped": p.Counters.TxDropped,
				"rx_multicast": p.Counters.RxMulticast,
			}}
		}
	}
	// STP topology changes across ports, as a switch-wide count.
	stpChanges := 0
	macsInUse := 0
	for _, p := range snap.Ports {
		stpChanges += p.Health.STPChanges
		macsInUse += len(p.MACs)
	}
	if sys.STPTopologyChanges > 0 {
		stpChanges = sys.STPTopologyChanges // the bridge's own count, where the device keeps one
	}
	m["stp_topology_change_count"] = stpChanges
	if !sys.STPLastTopologyChange.IsZero() {
		// as the ECS Aggregation reports it (inform-ecs-aggregation-uswf066.json)
		m["stp_last_topology_change_timestamp"] = sys.STPLastTopologyChange.UTC().Format("2006-01-02T15:04:05")
	}
	m["total_mac_in_used"] = macsInUse
	// A power device reports its outlets the way a switch reports its ports.
	// hw_caps is load-bearing here: without the outlet bit the controller
	// accepts the inform, stores no outlet table and logs nothing, so the
	// device adopts and shows no outlets at all.
	if len(snap.Outlets) > 0 {
		m["outlet_table"] = outletTable(desc, snap)
		m["outlet_enabled"] = true
		m["hw_caps"] = HWCapsOutlet
		// Keys every real USP-PDU-Pro sends as literal values (eleven of them
		// captured on Network 10.6.106, all identical): no fan, no temperature
		// sensor, no PSU capacity, and power_source "0" -- which the one fed
		// from a UPS sends too, so it is a class constant, not mains-vs-battery.
		if _, has := m["has_fan"]; !has {
			m["has_fan"] = false
		}
		if !sys.HasTemperature {
			m["has_temperature"] = false
		}
		if _, has := m["total_max_power"]; !has {
			m["total_max_power"] = 0
		}
		m["power_source"] = "0"
		// What a real USP-PDU-Pro reports for the overview's Power Usage and
		// "x W of y W": the device's whole measured draw and its capacity.
		// Only sent when the device actually measures -- a fabricated 0 W
		// reads as a real measurement of an idle rack.
		if sys.HasPowerDraw {
			m["outlet_ac_power_consumption"] = fmt.Sprintf("%.3f", sys.PowerDrawW)
			if sys.PowerBudgetW > 0 {
				m["outlet_ac_power_budget"] = fmt.Sprintf("%.3f", sys.PowerBudgetW)
			}
		}
	}
	return m
}

// outletTable renders a power device's outlets.
//
// Two encodings are in service at once and a device uses the one its family
// uses. Rack PDUs describe an outlet with a small outlet_caps value beside an
// outlet_type and send their measurements as decimal strings; plugs, strips
// and the battery-backed models use the class bits with a has_relay/
// has_metering pair and no outlet_type. The capability value is what the
// controller itself tests, and this bridge presents a rack PDU, so the legacy
// form is what it sends.
//
// Neither an outlet's name nor its cycle policy is reported. Both belong to
// the controller, which holds them alongside the overrides and merges them
// onto the entry it stores -- and that merge is also its change test, so a
// device that reports them back reports nothing new and has its whole table
// dropped. Silently.
func outletTable(desc inform.Descriptor, snap *devicemodel.Snapshot) []map[string]any {
	base := OutletIndexBase(desc.Model)
	table := make([]map[string]any, 0, len(snap.Outlets)+base-1)
	// The claimed model may have outlets the real device does not: the
	// USP-PDU-Pro's 1-4 are USB, and a rack PDU has none. Reporting nothing
	// for them leaves the controller showing its own default -- four outlets
	// that look enabled and switchable but are not there at all. They are
	// reported instead as present-but-off with no relay, on every inform, so
	// a controller that tries to switch one is corrected on the next cycle
	// rather than silently disagreeing with the hardware forever.
	for i := 1; i < base; i++ {
		table = append(table, map[string]any{
			"index":       i,
			"relay_state": false,
			"outlet_caps": 0,
			"outlet_type": outletTypeUSB,
			// A real USP-PDU-Pro sends relay_group on its USB rows and only
			// those (every AC row lacks it), and the value is the outlet's
			// own index -- 1, 2, 3, 4 across all eleven captured devices, not
			// one shared group as the upstream comment supposed. Mirrored so
			// the placeholder has the shape of the thing it stands in for.
			"relay_group":                i,
			"power_fault":                false,
			"power_warning":              false,
			"relay_activation_countdown": 0,
			"relay_activation_time":      0,
			"modem_power_cycle_count":    0,
		})
	}
	for _, o := range snap.Outlets {
		caps := 0
		if o.Switchable {
			caps |= outletCapHasRelay
		}
		if o.HasMetering {
			caps |= outletCapPowerMeter
		}
		entry := map[string]any{
			"index":       o.Index + base - 1,
			"relay_state": o.On,
			"outlet_caps": caps,
			"outlet_type": outletTypeAC,
			// The emulated device has no faults to report and nothing
			// pending, so these are the quiet values a real rack PDU sends
			// on every outlet, metered or not.
			"power_fault":                false,
			"power_warning":              false,
			"relay_activation_countdown": 0,
			"relay_activation_time":      0,
			"modem_power_cycle_count":    0,
		}
		if o.HasMetering {
			// Decimal strings, which is what this family sends; a bare
			// number is the other family's spelling. An outlet that does
			// not meter omits these entirely rather than reporting zeros,
			// because a zero reads as a real measurement of no load.
			entry["outlet_voltage"] = fmt.Sprintf("%.3f", o.VoltageV)
			entry["outlet_current"] = fmt.Sprintf("%.3f", o.CurrentA)
			entry["outlet_power"] = fmt.Sprintf("%.3f", o.PowerW)
		}
		table = append(table, entry)
	}
	// Slots the model draws beyond the device's own outlets (a UPS 2U draws
	// eight; a two-group UPS reports two). Present-but-off with no relay, as
	// the AC row shape without a relay_group, so nothing phantom is offered.
	highest := 0
	for _, e := range table {
		if i, _ := e["index"].(int); i > highest {
			highest = i
		}
	}
	for i := highest + 1; i <= OutletCount(desc.Model); i++ {
		table = append(table, map[string]any{
			"index":                      i,
			"relay_state":                false,
			"outlet_caps":                0,
			"outlet_type":                outletTypeAC,
			"power_fault":                false,
			"power_warning":              false,
			"relay_activation_countdown": 0,
			"relay_activation_time":      0,
			"modem_power_cycle_count":    0,
		})
	}
	return table
}

// trailingInt returns the number at the end of s ("one00GigE48" -> 48), 0 if none.
// remotePortIndex turns an LLDP port ID into the neighbour's 1-based port
// index. UniFi devices advertise "Port N" (already 1-based) or an interface
// name with a zero-based number ("twenty5GigE41" is port 42, "one00GigE48"
// is port 49); anything else keeps its trailing number.
func remotePortIndex(portID string) int {
	if n, err := strconv.Atoi(strings.TrimPrefix(portID, "Port ")); err == nil {
		return n
	}
	if strings.HasSuffix(strings.ToLower(portID), "gige"+strconv.Itoa(trailingInt(portID))) {
		return trailingInt(portID) + 1
	}
	return trailingInt(portID)
}

func trailingInt(s string) int {
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	n, _ := strconv.Atoi(s[i:])
	return n
}

// unifiMedia maps the neutral media vocabulary onto the controller's port
// media labels (seen in its hardware DB: GE, 2.5GbE, 10GbE, SFP, SFP+,
// SFP28, QSFP28). "" = keep the profile's label.
func unifiMedia(m devicemodel.Media) string {
	switch m {
	case devicemodel.MediaCopper1G:
		return "GE"
	case devicemodel.MediaCopper2G5:
		return "2.5GbE"
	case devicemodel.MediaCopper10G:
		return "10GbE"
	case devicemodel.MediaSFP:
		return "SFP"
	case devicemodel.MediaSFPPlus:
		return "SFP+"
	case devicemodel.MediaSFP28:
		return "SFP28"
	case devicemodel.MediaQSFPPlus:
		return "QSFP+"
	case devicemodel.MediaQSFP28:
		return "QSFP28"
	}
	return ""
}

func isCopper(m devicemodel.Media) bool {
	switch m {
	case devicemodel.MediaCopper1G, devicemodel.MediaCopper2G5, devicemodel.MediaCopper10G:
		return true
	}
	return false
}

// netmaskFor returns the dotted netmask of the switch address ip, from the
// snapshot's own interface addresses; "" if unknown.
func netmaskFor(snap *devicemodel.Snapshot, ip string) string {
	if snap == nil {
		return ""
	}
	for _, a := range snap.System.Addresses {
		if a.IP == ip && a.PrefixLen > 0 && a.PrefixLen <= 32 {
			m := net.CIDRMask(a.PrefixLen, 32)
			return net.IP(m).String()
		}
	}
	return ""
}

// serviceMAC is the management interface's MAC to report as the service
// interface — but only while that port is unplugged. A UniFi switch's
// service interface is never seen on the wire; if ours is cabled, another
// UniFi switch has that MAC as a client on one of its ports, and naming it
// the service MAC gives the controller a second location for the device.
func serviceMAC(snap *devicemodel.Snapshot, deviceMAC string) string {
	if snap == nil || snap.System.MgmtMAC == "" || snap.System.MgmtMAC == deviceMAC {
		return ""
	}
	for _, o := range snap.System.OOBInterfaces {
		if o.Up {
			return ""
		}
	}
	return snap.System.MgmtMAC
}

// lldpTable reports LLDP neighbours in the controller's shape.
func lldpTable(desc inform.Descriptor, snap *devicemodel.Snapshot) []map[string]any {
	if snap == nil {
		return nil
	}
	ifname := map[int]string{}
	for _, pp := range desc.Ports {
		ifname[pp.PortIdx] = pp.IfName
	}
	var table []map[string]any
	for _, p := range snap.Ports {
		if p.Neighbor == nil {
			continue
		}
		name := ifname[p.Index]
		if p.IfName != "" {
			name = p.IfName
		}
		e := map[string]any{
			"local_port_idx":  p.Index,
			"local_port_name": name,
			"chassis_id":      p.Neighbor.ChassisID,
			"port_id":         p.Neighbor.PortID,
			"is_wired":        true,
		}
		// UniFi devices advertise zero-based interface names ("twenty5GigE41"
		// is port 42; "one00GigE48" is port 49). The controller maps the
		// SFP28 form for its own switches; report the 1-based "Port N" form
		// it always understands, so a neighbour on a QSFP28 port resolves.
		if n := remotePortIndex(p.Neighbor.PortID); n > 0 && strings.HasSuffix(strings.ToLower(p.Neighbor.PortID), "gige"+strconv.Itoa(n-1)) {
			e["port_id"] = "Port " + strconv.Itoa(n)
		}
		if p.Neighbor.ManagementIP != "" {
			e["mgmt_ips"] = []string{p.Neighbor.ManagementIP} // as UniFi switches report their neighbours
		}
		table = append(table, e)
	}
	sort.Slice(table, func(i, j int) bool { return table[i]["local_port_idx"].(int) < table[j]["local_port_idx"].(int) })
	return table
}

// sysStats reports CPU/memory. Memory is in bytes on the wire; the
// snapshot carries kB. Without a snapshot, unifi-emu's placeholder values.
func sysStats(snap *devicemodel.Snapshot) map[string]any {
	if snap == nil || snap.System.MemTotalKB == 0 {
		return map[string]any{"cpu": 1.5, "mem_total": 134217728, "mem_used": 67108864, "mem_buffer": 16777216}
	}
	s := snap.System
	m := map[string]any{
		"cpu":        s.CPUPercent,
		"mem_total":  s.MemTotalKB * 1024,
		"mem_used":   s.MemUsedKB * 1024,
		"mem_buffer": s.MemBufferKB * 1024,
	}
	if len(s.LoadAvg) == 3 {
		m["loadavg_1"] = fmt.Sprintf("%.2f", s.LoadAvg[0])
		m["loadavg_5"] = fmt.Sprintf("%.2f", s.LoadAvg[1])
		m["loadavg_15"] = fmt.Sprintf("%.2f", s.LoadAvg[2])
	}
	return m
}

// systemStats is the `system-stats` object UniFi switches send alongside
// sys_stats: percentages as strings. The UI's "Memory Usage" reads mem here.
func systemStats(snap *devicemodel.Snapshot, uptime int64) map[string]any {
	if snap == nil || snap.System.MemTotalKB == 0 {
		return map[string]any{}
	}
	s := snap.System
	return map[string]any{
		"cpu":    fmt.Sprintf("%.1f", s.CPUPercent),
		"mem":    fmt.Sprintf("%.1f", 100*float64(s.MemUsedKB)/float64(s.MemTotalKB)),
		"uptime": strconv.FormatInt(uptime, 10),
	}
}

// macTableCapability mirrors what UniFi switches report for the MAC table
// pressure card; thresholds follow the ratios seen on a real switch
// (warning at 66%, critical at 79% of capacity).
func macTableCapability(snap *devicemodel.Snapshot) map[string]any {
	if snap == nil || snap.System.MACTableCapacity == 0 {
		return nil
	}
	c := snap.System.MACTableCapacity
	return map[string]any{
		"capacity": c, "count": snap.System.MACTableUsed,
		"threshold_warning": c * 66 / 100, "threshold_critical": c * 79 / 100,
	}
}

// dot1xReport is a port's dot1x_mode and dot1x_status as a UniFi switch
// reports them. Captured: "unknown"/"disabled" with 802.1X off (every
// capture) and "force_auth"/"authorized" for a force-authorised port (the
// site's own switches' records). The rest is not captured (docs/drivers/
// sonic.md §11.26.9): the mode is taken to be one of force_auth,
// force_unauth, auto, mac_based and unknown, the status one of authorized,
// unauthorized and disabled, and Multiple Credentials is taken to report
// "auto" as Credentials does. A controlled port is
// "authorized" while any host is admitted. Not captured from a controller.
func dot1xReport(p devicemodel.Port) (mode, status string) {
	state := func() string {
		if len(p.Dot1XAuthorized) > 0 {
			return "authorized"
		}
		return "unauthorized"
	}
	switch p.Dot1X {
	case devicemodel.Dot1XForceAuthorized:
		return "force_auth", "authorized"
	case devicemodel.Dot1XForceUnauthorized:
		return "force_unauth", "unauthorized"
	case devicemodel.Dot1XAuto, devicemodel.Dot1XMultiHost:
		return "auto", state()
	case devicemodel.Dot1XMACBased:
		return "mac_based", state()
	}
	return "unknown", "disabled"
}
