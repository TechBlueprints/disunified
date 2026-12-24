package arubamas

import (
	"context"
	"fmt"
	"log"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The show commands one poll runs, in one pty session. Each is a command the
// switch was captured answering (docs/fixtures/aruba-mas-7.4.1); a port's
// VLAN comes from `show trunk`/`show vlan` rather than a per-port
// `show interface-config`, which would cost 28 extra round trips.
var commands = []string{
	"show version",
	"show hostname",
	"show inventory",
	"show interface",
	"show interface status",
	"show interface transceivers",
	"show vlan",
	"show trunk",
	"show mac-address-table",
	"show lldp neighbor",
	"show spanning-tree",
	"show ip interface brief",
	"show ip route",
	"show arp",
	"show memory",
	"show cpu",
	"show poe",
	"show running-config",
}

// collector turns one batch of CLI output into a snapshot, and corrects a
// port's description from its LLDP neighbour when the two disagree (see
// desc.go).
type collector struct {
	tr  Transport
	Log *log.Logger
	// Describe: correct a port's description from its LLDP neighbour. Off,
	// the switch's configuration is reported as it stands.
	Describe bool
	// replaced is, per port index, the description this collector last
	// rewrote (desc.go). The controller's override still carries it, so the
	// namer offers it as a name of ours to replace. Collect writes it while
	// a provision may read it, hence descMu.
	descMu   sync.Mutex
	replaced map[int]string
}

// replacedDescription is the description this collector rewrote for a port.
func (c *collector) replacedDescription(idx int) (string, bool) {
	if c == nil {
		return "", false
	}
	c.descMu.Lock()
	defer c.descMu.Unlock()
	s, ok := c.replaced[idx]
	return s, ok
}

// Collect runs every command and builds the snapshot.
func (c *collector) Collect(ctx context.Context) (*devicemodel.Snapshot, error) {
	out, err := c.tr.Run(ctx, commands)
	if err != nil {
		return nil, err
	}
	if len(out) != len(commands) {
		return nil, fmt.Errorf("aruba-mas: %d outputs for %d commands", len(out), len(commands))
	}
	byCmd := make(map[string]string, len(commands))
	for i, cmd := range commands {
		byCmd[cmd] = out[i]
	}
	snap, changes, err := c.build(byCmd)
	if err != nil {
		return nil, err
	}
	c.reconcile(ctx, snap, changes)
	return snap, nil
}

// reconcile writes the descriptions LLDP corrected and reports the new names
// in this same snapshot, so the inform that follows carries them. A failed
// write leaves the reported description as the switch still has it, and the
// next poll asks again.
func (c *collector) reconcile(ctx context.Context, snap *devicemodel.Snapshot, changes []descriptionChange) {
	if len(changes) == 0 || !c.Describe {
		return
	}
	written := c.applyDescriptions(ctx, changes)
	if len(written) == 0 {
		return
	}
	for i := range snap.Ports {
		p := &snap.Ports[i]
		desc, ok := written[p.IfName]
		if !ok {
			continue
		}
		p.Description = desc
		p.Name = desc
	}
	// The controller's port names are its own; the layout signature the loop
	// watches does not carry descriptions, so a rewrite is reported the way
	// a lane write is, to make the loop provision again from this snapshot.
	snap.Described = append(snap.Described[:0], writtenIndexes(snap, written)...)
	if err := c.saveDescriptions(ctx); err != nil {
		c.logf("[aruba-mas] save configuration after %d description writes: %v (retried next poll)", len(written), err)
	}
}

// portIndexOf maps a CLI interface name to the controller's front-panel port
// index: GE0/0/N is N+1 (1–24), GE0/1/N is 25+N (25–28). MGMT is not a
// front-panel port.
func portIndexOf(name string) int {
	prefix, n, ok := splitPortName(name)
	if !ok {
		return 0
	}
	switch prefix {
	case "GE0/0/":
		if n >= 0 && n < 24 {
			return n + 1
		}
	case "GE0/1/":
		if n >= 0 && n < 4 {
			return 25 + n
		}
	}
	return 0
}

func (c *collector) build(byCmd map[string]string) (*devicemodel.Snapshot, []descriptionChange, error) {
	ver, err := parseVersion(byCmd["show version"])
	if err != nil {
		return nil, nil, err
	}
	inv := parseInventory(byCmd["show inventory"])
	ifaces, err := parseInterfaces(byCmd["show interface"])
	if err != nil {
		return nil, nil, err
	}
	status, err := parseInterfaceStatus(byCmd["show interface status"])
	if err != nil {
		return nil, nil, err
	}
	vlans, err := parseVLANs(byCmd["show vlan"])
	if err != nil {
		return nil, nil, err
	}
	trunks, err := parseTrunks(byCmd["show trunk"])
	if err != nil {
		return nil, nil, err
	}
	optics := parseTransceivers(byCmd["show interface transceivers"])
	lldp, err := parseLLDP(byCmd["show lldp neighbor"])
	if err != nil {
		return nil, nil, err
	}
	stp := parseSpanningTree(byCmd["show spanning-tree"])
	addrs := parseIPInterfaces(byCmd["show ip interface brief"])
	macRows := parseMACTable(byCmd["show mac-address-table"])
	memTotal, memUsed := parseMemory(byCmd["show memory"])
	cfg := byCmd["show running-config"]
	poeTotal := parsePoETotal(byCmd["show poe"])

	snap := &devicemodel.Snapshot{TakenAt: time.Now()}
	sys := &snap.System
	sys.Vendor = "Aruba"
	sys.Model = inv.Model
	if sys.Model == "" {
		sys.Model = ver.Model
	}
	sys.Version = ver.Version
	sys.Hostname = parseHostname(byCmd["show hostname"])
	sys.Uptime = ver.Uptime
	sys.Serial = inv.Serial
	sys.MAC = inv.MAC
	sys.Timezone = parseTimezone(cfg)
	sys.NTPServers = parseNTPServers(cfg)
	sys.CPUPercent = parseCPU(byCmd["show cpu"])
	sys.MemTotalKB = memTotal
	if sys.MemTotalKB == 0 {
		sys.MemTotalKB = ver.MemTotal
	}
	sys.MemUsedKB = memUsed
	sys.ARP = parseARP(byCmd["show arp"])
	if gw, ok := parseDefaultRoute(byCmd["show ip route"]); ok {
		sys.Gateway = gw
		if mac, ok := sys.ARP[gw]; ok {
			sys.GatewayMAC = mac
		}
	}
	if cpu, ok := inv.TempsC["CPU Temp"]; ok {
		sys.TemperatureC, sys.HasTemperature = cpu, true
	} else if len(inv.TempsC) > 0 {
		// The switch labels its sensors by name; without a CPU sensor, the
		// hottest one is the best single number a one-value field can carry.
		var hottest float64
		for _, v := range inv.TempsC {
			if v > hottest {
				hottest = v
			}
		}
		sys.TemperatureC, sys.HasTemperature = hottest, true
	}
	if inv.PSUPresent {
		psu := devicemodel.PSU{
			Slot: "1", Present: true, OK: true, HotSwap: true,
			Model: inv.PSUModel, Serial: inv.PSUSerial, CapacityW: inv.PSUCapW,
		}
		for _, name := range []string{"PSU Temp0", "PSU Temp1"} {
			if v, ok := inv.TempsC[name]; ok {
				psu.TempsC = append(psu.TempsC, v)
			}
		}
		// The supply's own tachometers are the "Power Supply Fan N" readings.
		var fanNames []string
		for name := range inv.FansRPM {
			if strings.HasPrefix(name, "Power Supply Fan") {
				fanNames = append(fanNames, name)
			}
		}
		sort.Strings(fanNames)
		for _, name := range fanNames {
			psu.FanRPM = append(psu.FanRPM, inv.FansRPM[name])
		}
		sys.PSUs = []devicemodel.PSU{psu}
		// The PoE budget is the supply's capacity less the switch's own draw,
		// which this build does not report; report the capacity and the load
		// the PoE table does carry.
		sys.PowerBudgetW = inv.PSUCapW
		sys.PowerDrawW = float64(poeTotal) / 1000
		sys.HasPowerDraw = true
	}
	sys.STPMode = stp.Mode
	sys.STPPriority = stp.Priority
	sys.STPRoot = stp.Root

	sys.Addresses = nil
	for _, a := range addrs {
		if a.IP != "" {
			sys.Addresses = append(sys.Addresses, devicemodel.IfAddress{Iface: a.Iface, IP: a.IP, PrefixLen: a.PrefixLen})
		}
	}
	// MGMT is a separate out-of-band port; it answers nowhere on this site
	// (no address configured, no link).
	sys.OOBInterfaces = nil
	for _, a := range addrs {
		if a.Iface == "mgmt" {
			sys.OOBInterfaces = append(sys.OOBInterfaces, devicemodel.OOBInterface{Name: "MGMT", Up: a.LinkUp, IP: a.IP, AdminDown: !a.AdminUp})
		}
	}

	snap.MACTable, sys.MACTableUsed = buildMACTable(macRows)

	portNames := make([]string, 0, len(ifaces))
	for name := range ifaces {
		if name == "MGMT" {
			continue
		}
		portNames = append(portNames, name)
	}
	sort.Slice(portNames, func(i, j int) bool { return portIndexOf(portNames[i]) < portIndexOf(portNames[j]) })

	for _, name := range portNames {
		idx := portIndexOf(name)
		if idx == 0 {
			continue
		}
		blk := ifaces[name]
		// The operator's `description`, which the switch prints as
		// "Interface is <text>" in `show interface` — already collected, so no
		// extra command. ArubaOS fills that field with the generated interface
		// name (GE0/0/7) when nobody described the port; parseInterfaces drops
		// that case, so an empty Desc means "unnamed" and the port keeps the
		// controller's own label.
		pname := fmt.Sprintf("Port %d", idx)
		if blk.Desc != "" {
			pname = blk.Desc
		}
		p := devicemodel.Port{
			Index: idx, IfName: name, Name: pname, Present: true, Enabled: blk.AdminUp,
			Up: blk.LinkUp, AutoNeg: blk.AutoNeg, MTU: blk.MTU,
			Description: blk.Desc, Counters: blk.Counters,
		}
		// What the port can run, not what it negotiated: the copper ports are
		// 10/100/1000Base-T, the cages 1G/10G SFP+.
		if strings.HasPrefix(name, "GE0/1/") {
			p.Media = devicemodel.MediaSFPPlus
			p.SpeedCaps = []int{1000, 10000}
		} else {
			p.Media = devicemodel.MediaCopper1G
			p.SpeedCaps = []int{10, 100, 1000}
		}
		if blk.MTU == 0 {
			p.MTU = 1514
		}
		if blk.LinkUp {
			p.SpeedMbps = blk.SpeedMbps
			p.FullDuplex = blk.FullDuplex
		}
		// Link flaps: ArubaOS counts them, but a flap counter cannot say how
		// many STP transitions it was; the controller's link-change counter is
		// the one the health card reads. 2N+1 while up, 2N while down is the
		// convention the EOS driver established.
		if blk.Flaps > 0 {
			if blk.LinkUp {
				p.Health.LinkChanges = uint64(2*blk.Flaps + 1)
			} else {
				p.Health.LinkChanges = uint64(2 * blk.Flaps)
			}
		} else if blk.LinkUp {
			p.Health.LinkChanges = 1
		}
		if st, ok := stp.Ports[name]; ok {
			p.STPState, p.STPRole = st.State, st.Role
		} else {
			p.STPState = "disabled"
		}
		if o, ok := optics[name]; ok {
			o := o
			p.Optic = &o
			p.Present = true
		} else if strings.HasPrefix(name, "GE0/1/") {
			// An empty SFP+ cage: the port exists, the module does not.
			p.Present = false
			p.Reserved = true
		}
		// The VLAN view: a trunk port carries a set, an access port one.
		if st, ok := status[name]; ok {
			p.VLAN = portVLAN(name, st.Vlan, trunks, vlans)
		}
		snap.Ports = append(snap.Ports, p)
	}

	// Neighbours: the CLI truncates a chassis MAC to 16 characters, so one is
	// reported only when a whole MAC survives; the name and port id are what
	// the topology view needs.
	for _, row := range lldp {
		idx := portIndexOf(row.Local)
		if idx == 0 {
			continue
		}
		for i := range snap.Ports {
			if snap.Ports[i].Index != idx {
				continue
			}
			n := &devicemodel.Neighbor{
				SystemName: row.SystemName, PortID: row.Remote, ChassisID: completeMAC(row.ChassisID),
			}
			n.IsBridge = strings.Contains(row.Caps, "B")
			n.IsRouter = strings.Contains(row.Caps, "R")
			snap.Ports[i].Neighbor = n
		}
	}

	snap.VLANs = make([]int, 0, len(vlans))
	for id := range vlans {
		snap.VLANs = append(snap.VLANs, id)
	}
	sort.Ints(snap.VLANs)

	snap.UplinkHint = firstLLDPUplink(snap.Ports)
	return snap, reconcileDescriptions(ifaces, lldp), nil
}

// writtenIndexes lists the ports whose description this poll rewrote.
func writtenIndexes(snap *devicemodel.Snapshot, written map[string]string) []int {
	out := make([]int, 0, len(written))
	for _, p := range snap.Ports {
		if _, ok := written[p.IfName]; ok {
			out = append(out, p.Index)
		}
	}
	return out
}

// portVLAN builds a port's VLAN view from the trunk table for a trunk, or
// from its access VLAN otherwise.
func portVLAN(name string, accessVLAN int, trunks map[string]trunkRow, vlans map[int][]string) devicemodel.PortVLAN {
	if tr, ok := trunks[name]; ok {
		pv := devicemodel.PortVLAN{Mode: "trunk", NativeVLAN: tr.Native, AllowAll: tr.AllowAll, Allowed: tr.Allowed}
		if pv.AllowAll {
			for id := range vlans {
				if id != pv.NativeVLAN {
					pv.Allowed = append(pv.Allowed, id)
				}
			}
			sort.Ints(pv.Allowed)
		}
		return pv
	}
	return devicemodel.PortVLAN{Mode: "access", NativeVLAN: accessVLAN, Allowed: []int{accessVLAN}}
}

// firstLLDPUplink is the fallback when no uplink is pinned: the first port
// whose neighbour is a router, else the first bridge.
func firstLLDPUplink(ports []devicemodel.Port) int {
	bridge := 0
	for _, p := range ports {
		if p.Neighbor == nil || !p.Up {
			continue
		}
		if p.Neighbor.IsRouter {
			return p.Index
		}
		if bridge == 0 && p.Neighbor.IsBridge {
			bridge = p.Index
		}
	}
	return bridge
}

// buildMACTable resolves each learned address's interface name to a
// front-panel index and returns the table with the number of entries.
func buildMACTable(rows []macRow) ([]devicemodel.MACEntry, int) {
	out := make([]devicemodel.MACEntry, 0, len(rows))
	for _, r := range rows {
		idx := portIndexOf(r.Interface)
		out = append(out, devicemodel.MACEntry{MAC: r.MAC, VLAN: r.VLAN, PortIndex: idx})
	}
	return out, len(out)
}
