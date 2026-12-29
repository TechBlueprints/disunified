package aristaeos

import (
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The structs below are the subset of each command's JSON that the collector
// reads, with field names exactly as EOS 4.26.14M emits them (see
// docs/fixtures/arista-eos-4.26.14M). Unknown fields are ignored by encoding/json.

type showVersion struct {
	ModelName        string  `json:"modelName"`
	SerialNumber     string  `json:"serialNumber"`
	SystemMacAddress string  `json:"systemMacAddress"`
	Version          string  `json:"version"`
	Uptime           float64 `json:"uptime"`
	BootupTimestamp  float64 `json:"bootupTimestamp"` // Unix seconds
	MemTotal         uint64  `json:"memTotal"`
	MemFree          uint64  `json:"memFree"`
}

type showHostname struct {
	Hostname string `json:"hostname"`
	FQDN     string `json:"fqdn"`
}

type showInterfaces struct {
	Interfaces map[string]eosInterface `json:"interfaces"`
}

type eosInterface struct {
	Name               string `json:"name"`
	InterfaceStatus    string `json:"interfaceStatus"`    // connected | notconnect | disabled | errdisabled | ...
	LineProtocolStatus string `json:"lineProtocolStatus"` // up | down | notPresent
	Bandwidth          int64  `json:"bandwidth"`          // bits/s
	Duplex             string `json:"duplex"`             // duplexFull | duplexHalf | duplexUnknown
	MTU                int    `json:"mtu"`
	Hardware           string `json:"hardware"`
	Description        string `json:"description"`
	PhysicalAddress    string `json:"physicalAddress"`
	InterfaceAddress   []struct {
		PrimaryIP struct {
			Address string `json:"address"`
			MaskLen int    `json:"maskLen"`
		} `json:"primaryIp"`
	} `json:"interfaceAddress"`
	Counters *eosCounters `json:"interfaceCounters"`
}

type eosCounters struct {
	InOctets          uint64  `json:"inOctets"`
	OutOctets         uint64  `json:"outOctets"`
	InUcastPkts       uint64  `json:"inUcastPkts"`
	InMulticastPkts   uint64  `json:"inMulticastPkts"`
	InBroadcastPkts   uint64  `json:"inBroadcastPkts"`
	OutUcastPkts      uint64  `json:"outUcastPkts"`
	OutMulticastPkts  uint64  `json:"outMulticastPkts"`
	OutBroadcastPkts  uint64  `json:"outBroadcastPkts"`
	InDiscards        uint64  `json:"inDiscards"`
	OutDiscards       uint64  `json:"outDiscards"`
	TotalInErrors     uint64  `json:"totalInErrors"`
	TotalOutErrors    uint64  `json:"totalOutErrors"`
	LinkStatusChanges uint64  `json:"linkStatusChanges"`
	LastClear         float64 `json:"lastClear"` // Unix seconds: boot, or the last `clear counters`
}

type showLLDPNeighborsDetail struct {
	LLDPNeighbors map[string]struct {
		Info []struct {
			ChassisID           string `json:"chassisId"`
			SystemName          string `json:"systemName"`
			SystemDescription   string `json:"systemDescription"`
			ManagementAddresses []struct {
				Address     string `json:"address"`
				AddressType string `json:"addressType"`
			} `json:"managementAddresses"`
			NeighborInterfaceInfo struct {
				InterfaceIDv2        string `json:"interfaceId_v2"`
				InterfaceID          string `json:"interfaceId"`
				InterfaceDescription string `json:"interfaceDescription"`
			} `json:"neighborInterfaceInfo"`
			SystemCapabilities struct {
				Bridge bool `json:"bridge"`
				Router bool `json:"router"`
			} `json:"systemCapabilities"`
		} `json:"lldpNeighborInfo"`
	} `json:"lldpNeighbors"`
}

type showProcessesTop struct {
	TimeInfo struct {
		LoadAvg []float64 `json:"loadAvg"`
	} `json:"timeInfo"`
	CPUInfo struct {
		CPUs struct {
			Idle float64 `json:"idle"`
		} `json:"%Cpu(s)"`
	} `json:"cpuInfo"`
	MemInfo struct {
		Physical struct {
			MemTotal  uint64 `json:"memTotal"`
			MemUsed   uint64 `json:"memUsed"`
			MemFree   uint64 `json:"memFree"`
			MemBuffer uint64 `json:"memBuffer"`
		} `json:"physicalMem"`
	} `json:"memInfo"`
}

type showSystemEnvTemperature struct {
	SystemStatus string `json:"systemStatus"`
	TempSensors  []struct {
		Name               string  `json:"name"`
		CurrentTemperature float64 `json:"currentTemperature"`
	} `json:"tempSensors"`
}

// ethRe matches front-panel names: Ethernet<slot> or Ethernet<slot>/<lane>.
var ethRe = regexp.MustCompile(`^Ethernet(\d+)(?:/(\d+))?$`)

// parseEthName returns (slot, lane, ok). lane is 0 for an unsplit port.
func parseEthName(name string) (int, int, bool) {
	m := ethRe.FindStringSubmatch(name)
	if m == nil {
		return 0, 0, false
	}
	slot, _ := strconv.Atoi(m[1])
	lane := 0
	if m[2] != "" {
		lane, _ = strconv.Atoi(m[2])
	}
	return slot, lane, true
}

// mediaFor maps EOS's interfaceType (from `show interfaces status`) plus the
// configured bandwidth onto the neutral Media vocabulary. When no optic is
// present EOS says "Not Present" (or "N/A" for breakout lanes), so the cage
// type is inferred from the configured speed instead.
func mediaFor(interfaceType string, bandwidth int64) devicemodel.Media {
	t := strings.ToUpper(interfaceType)
	switch {
	case strings.HasSuffix(t, "BASE-T") || t == "10/100/1000" || strings.HasSuffix(t, "BASE-TX"):
		switch {
		case strings.HasPrefix(t, "10G"):
			return devicemodel.MediaCopper10G
		case strings.HasPrefix(t, "2.5G"):
			return devicemodel.MediaCopper2G5
		default:
			return devicemodel.MediaCopper1G
		}
	case strings.HasPrefix(t, "100GBASE"), strings.HasPrefix(t, "100G"):
		return devicemodel.MediaQSFP28
	case strings.HasPrefix(t, "40GBASE"), strings.HasPrefix(t, "40G"):
		return devicemodel.MediaQSFPPlus
	case strings.HasPrefix(t, "25GBASE"), strings.HasPrefix(t, "25G"):
		return devicemodel.MediaSFP28
	case strings.HasPrefix(t, "10GBASE"), strings.HasPrefix(t, "10G"):
		return devicemodel.MediaSFPPlus
	case strings.HasPrefix(t, "1000BASE"), strings.HasPrefix(t, "1G"):
		return devicemodel.MediaSFP
	}
	// "Not Present", "N/A", "" — infer from configured speed.
	switch {
	case bandwidth >= 100_000_000_000:
		return devicemodel.MediaQSFP28
	case bandwidth >= 40_000_000_000:
		return devicemodel.MediaQSFPPlus
	case bandwidth >= 25_000_000_000:
		return devicemodel.MediaSFP28
	case bandwidth >= 10_000_000_000:
		return devicemodel.MediaSFPPlus
	case bandwidth > 0:
		return devicemodel.MediaSFP
	}
	return devicemodel.MediaUnknown
}

// ifUp is an interface's link state as the port table reports it.
func ifUp(ifc eosInterface) bool {
	return ifc.InterfaceStatus == "connected" || ifc.LineProtocolStatus == "up"
}

// clearedAtBoot is how close to `show version`'s bootupTimestamp an
// interface's lastClear must be for its counters to count from boot: the
// counters start within a second of it (the capture of 2026-09-19:
// 0.48 s), the first link event comes minutes later.
const clearedAtBoot = 60.0

// linkDrops is how many times an interface's link went down, from EOS's
// linkStatusChanges -- every transition, up or down, since lastClear.
// Transitions alternate, so the count and the state now fix the number of
// drops; the one thing the count does not say is how it started:
//
//   - counted from boot, EOS counts one transition per interface at the
//     start (every interface of the 2026-09-19 capture shows 1 while down
//     since boot, an SVI up since boot 2). That one is no drop, and the
//     link starts down after it: drops = (n-1)/2, whatever the state now;
//   - counted from a `clear counters` the count starts at 0 from whatever
//     the link was then (live 2026-11-15: 0 on every interface, up or
//     down, 14 h after a clear): a down link's last transition was a drop,
//     an up link's a rise, so drops = ceil(n/2) down, floor(n/2) up.
//
// An admin shutdown of a link that was not up counts nothing (live
// 2026-11-15, Ethernet2: notconnect -> disabled -> notconnect, 0 -> 0).
// bootAt 0 (no `show version` reading) is taken as counting from boot.
func linkDrops(c *eosCounters, up bool, bootAt float64) uint64 {
	if c == nil {
		return 0
	}
	n := c.LinkStatusChanges
	if bootAt == 0 || c.LastClear == 0 || c.LastClear-bootAt < clearedAtBoot {
		if n == 0 {
			return 0
		}
		return (n - 1) / 2
	}
	if up {
		return n / 2
	}
	return (n + 1) / 2
}

// linkChanges is what devicemodel's PortHealth.LinkChanges carries for a
// port that went down drops times and is up (or not) now: the transitions
// of a link that started down, so that half of it, rounded down, is the
// drop count the controller is sent.
func linkChanges(drops uint64, up bool) uint64 {
	if up {
		return 2*drops + 1
	}
	return 2 * drops
}

// portsFromInterfaces builds the front-panel port list from `show interfaces`,
// folding breakout lanes (Ethernet50/1..4) into their slot. media is keyed by
// EOS interface name (from `show interfaces status`, captured at startup);
// bootAt is `show version`'s bootupTimestamp (linkDrops).
func portsFromInterfaces(si showInterfaces, media map[string]devicemodel.Media, bootAt float64, key ifKey) ([]devicemodel.Port, error) {
	type slotAcc struct {
		port  devicemodel.Port
		lanes []string
		drops uint64 // the lanes' link drops, summed
	}
	slots := map[int]*slotAcc{}

	// In order: a cage takes its name and its speed from its first lane.
	for _, name := range slices.Sorted(maps.Keys(si.Interfaces)) {
		ifc := si.Interfaces[name]
		slot, lane, ok := key(name)
		if !ok {
			continue // Management1, Port-ChannelN, VlanN, ...
		}
		lanePort := devicemodel.Port{
			Index:       slot,
			IfName:      name,
			Interfaces:  []string{name},
			Description: ifc.Description,
			Media:       media[name],
			Lanes:       1,
			Present:     ifc.LineProtocolStatus != "notPresent",
			Enabled:     ifc.InterfaceStatus != "disabled",
			Up:          ifUp(ifc),
			FullDuplex:  ifc.Duplex == "duplexFull",
			MTU:         ifc.MTU,
		}
		if lanePort.Up {
			lanePort.SpeedMbps = int(ifc.Bandwidth / 1_000_000)
		}
		drops := linkDrops(ifc.Counters, lanePort.Up, bootAt)
		lanePort.Health.LinkChanges = linkChanges(drops, lanePort.Up)
		if c := ifc.Counters; c != nil {
			lanePort.Counters = devicemodel.Counters{
				RxBytes:   c.InOctets,
				TxBytes:   c.OutOctets,
				RxPackets: c.InUcastPkts + c.InMulticastPkts + c.InBroadcastPkts,
				TxPackets: c.OutUcastPkts + c.OutMulticastPkts + c.OutBroadcastPkts,
				RxErrors:  c.TotalInErrors,
				TxErrors:  c.TotalOutErrors,
				RxDropped: c.InDiscards,
				TxDropped: c.OutDiscards,

				RxMulticast: c.InMulticastPkts,
				RxBroadcast: c.InBroadcastPkts,
				TxMulticast: c.OutMulticastPkts,
				TxBroadcast: c.OutBroadcastPkts,
			}
		}

		acc, seen := slots[slot]
		if !seen {
			acc = &slotAcc{port: lanePort, drops: drops}
			slots[slot] = acc
		} else {
			// Fold: any lane up => slot up; counters summed; speed is the
			// lane speed (the controller shows one port, and "4x25G" is
			// better read as 25G than as 100G).
			p := &acc.port
			p.Up = p.Up || lanePort.Up
			p.Present = p.Present || lanePort.Present
			p.Enabled = p.Enabled || lanePort.Enabled
			if p.SpeedMbps == 0 {
				p.SpeedMbps = lanePort.SpeedMbps
			}
			p.FullDuplex = p.FullDuplex || lanePort.FullDuplex
			p.Counters.Add(lanePort.Counters)
			acc.drops += drops
			// The cage's drops are its lanes' together; summing the
			// lanes' LinkChanges would count each up lane's rise.
			p.Health.LinkChanges = linkChanges(acc.drops, p.Up)
			p.Interfaces = append(p.Interfaces, name)
			if p.Media == devicemodel.MediaUnknown {
				p.Media = lanePort.Media
			}
			if p.Description == "" {
				p.Description = lanePort.Description
			}
		}
		acc.lanes = append(acc.lanes, name)
		_ = lane
	}

	ports := make([]devicemodel.Port, 0, len(slots))
	for _, acc := range slots {
		p := acc.port
		sort.Strings(p.Interfaces)
		if len(acc.lanes) > 1 {
			sort.Strings(acc.lanes)
			p.Lanes = len(acc.lanes)
			p.IfName = fmt.Sprintf("Ethernet%d", p.Index) // the slot, not lane 1
			// Lanes only exist in a QSFP cage; the per-lane media guess
			// (bandwidth-based, e.g. "SFP28" for a 25G lane) is wrong for
			// the cage as a whole.
			switch p.Media {
			case devicemodel.MediaQSFP28, devicemodel.MediaQSFPPlus:
			default:
				p.Media = devicemodel.MediaQSFP28
			}
		}
		if p.Name = p.Description; p.Name == "" {
			p.Name = p.IfName
		}
		ports = append(ports, p)
	}
	sort.Slice(ports, func(i, j int) bool { return ports[i].Index < ports[j].Index })
	return ports, nil
}

// applyLLDP attaches neighbours to ports. Lane names (Ethernet50/2) are
// mapped onto their folded slot.
func applyLLDP(ports []devicemodel.Port, ld showLLDPNeighborsDetail, key ifKey) {
	byIndex := map[int]*devicemodel.Port{}
	for i := range ports {
		byIndex[ports[i].Index] = &ports[i]
	}
	for ifname, entry := range ld.LLDPNeighbors {
		slot, _, ok := key(ifname)
		if !ok || len(entry.Info) == 0 {
			continue
		}
		p, ok := byIndex[slot]
		if !ok || p.Neighbor != nil {
			continue
		}
		in := entry.Info[0]
		n := &devicemodel.Neighbor{
			SystemName:      in.SystemName,
			SystemDesc:      in.SystemDescription,
			ChassisID:       strings.Trim(in.ChassisID, `"`),
			PortID:          in.NeighborInterfaceInfo.InterfaceIDv2,
			PortDescription: in.NeighborInterfaceInfo.InterfaceDescription,
			IsBridge:        in.SystemCapabilities.Bridge,
			IsRouter:        in.SystemCapabilities.Router,
		}
		if n.PortID == "" {
			n.PortID = strings.Trim(in.NeighborInterfaceInfo.InterfaceID, `"`)
		}
		for _, a := range in.ManagementAddresses {
			if a.AddressType == "ipv4" {
				n.ManagementIP = a.Address
				break
			}
		}
		p.Neighbor = n
	}
}

// applySTP sets STPState from whichever instance lists the port; ports STP
// does not mention are left "" (the presentation layer decides a default).
func applySTPStates(ports []devicemodel.Port, st showSpanningTreeFull, key ifKey) {
	states := map[int]string{}
	for _, inst := range st.Instances {
		for ifname, e := range inst.Interfaces {
			if slot, _, ok := key(ifname); ok {
				if cur, seen := states[slot]; !seen || cur != "forwarding" {
					states[slot] = e.State
				}
			}
		}
	}
	for i := range ports {
		ports[i].STPState = states[ports[i].Index]
	}
}

func decodeInto(raw json.RawMessage, cmd string, v any) error {
	if err := json.Unmarshal(raw, v); err != nil {
		return fmt.Errorf("parsing %q output: %w", cmd, err)
	}
	return nil
}

func uptime(seconds float64) time.Duration {
	return time.Duration(seconds * float64(time.Second))
}
