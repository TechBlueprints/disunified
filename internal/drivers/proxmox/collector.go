package proxmox

import (
	"context"
	_ "embed"
	"fmt"
	"log"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

//go:embed collect.sh
var collectScript string

// Collector turns one node's bridge into a devicemodel.Snapshot.
type Collector struct {
	r   Runner
	Log *log.Logger

	Bridge string // vmbr0
	Ports  int    // total ports presented
	// GuestPorts fixes the number of guest slots (ports 1..GuestPorts);
	// 0 derives it as Ports less this node's physical ports. A cluster
	// whose nodes have different NIC counts sets it, so every node takes
	// the same tags (docs/drivers/proxmox-on-node.md §5.2).
	GuestPorts int
	// NodeNumbering: number only the guests on this node (the guest slots
	// per node, a migrated guest gets a free slot on the destination)
	// instead of every guest in the cluster (the guest slots cluster-wide,
	// the same port number on every node). Default: cluster-wide.
	NodeNumbering bool

	cycleDelay time.Duration
	// ManageLLDP: keep lldpd on the node announcing this switch's identity
	// (chassis ID = the bridge's MAC, port ID = the NIC's port number,
	// on the primary uplink NIC only). Default on; the driver writes
	// /etc/lldpd.d/disunified.conf and restarts lldpd when it differs.
	ManageLLDP bool

	mu          sync.Mutex
	pendingTags []retag // guests on this node whose tags the last build asked to rewrite
	node        string  // this node's name: the first label of its hostname, as in /etc/pve/nodes/<name>
	last        *devicemodel.Snapshot
	prevCPU     cpuTimes
	nics        map[string]guestNIC // key -> guest NIC, cluster-wide, at the last collect
	keyOf       map[int]string      // port index -> guest key
	knownNames  map[int][]string    // labels a slot has carried (for renames)
	bridgeVIDs  []int               // bridge-vids from /etc/network/interfaces
	ntpManaged  string              // contents of the managed chrony sources file
	ntpOwn      []string            // chrony.conf's own live server/pool lines (the distribution's pool)
	snooping    bool                // bridge multicast_snooping
	guardable   bool                // nft is on the node and the bridge is VLAN-aware: DHCP guarding is claimed
	guard       guardState          // the driver's nft table as the last collect read it
	guardPorts  []guardPort         // this node's guest NICs, for the guard's rules
	nft         bool                // nft is on the node (the client Block's table, block.go)
	block       blockState          // the client Block's nft table as the last collect read it
	bridgeMAC   string              // the bridge's own MAC (the device MAC)
	stpOn       bool
	// STP through mstpd, when the node has it and the bridge runs under it
	// (docs/drivers/proxmox.md §4b). Without it STP is neither claimed nor touched.
	uplinks     map[int]uplink    // port index -> physical uplink, at the last collect
	bondModes   map[string]string // bond -> mode string from /proc/net/bonding
	mstpd       bool              // mstpctl is installed
	stpManaged  bool              // the bridge's STP is user-space (mstpd): stp_state 2
	stpVersion  string            // force-protocol-version: "rstp", "stp", "mstp"
	stpPriority int
	stpPorts    map[string]mstpPort // by bridge member
	warned      map[string]bool
	tagFailing  map[string]bool // "kind/vmid" whose tag write failed and has not yet succeeded (writeTags)

	// stateDir holds the record of ownBonds (lag.go); "" keeps it in memory.
	stateDir string
	ownBonds map[string]bool // bonds this bridge made or turned to LACP
	// lldpdRetry, ntpRetry: the file was written but the daemon did not take
	// it, which the file alone no longer shows.
	lldpdRetry, ntpRetry bool
	release              func() // gives the node back (claimNode)
}

// NewCollector wraps a runner with the defaults (vmbr0, 54 ports, the top
// 6 for the uplinks: the USW Leaf layout).
func NewCollector(r Runner) *Collector {
	return &Collector{r: r, Log: log.Default(), Bridge: "vmbr0", Ports: 54, ManageLLDP: true,
		knownNames: map[int][]string{}, warned: map[string]bool{}}
}

// Start runs the collector once so a missing tool, a bad key or a bridge
// that does not exist fails here.
func (c *Collector) Start(ctx context.Context) (*devicemodel.Snapshot, error) {
	snap, err := c.Collect(ctx)
	if err != nil {
		return nil, fmt.Errorf("proxmox startup: %w", err)
	}
	return snap, nil
}

// Close releases the runner.
func (c *Collector) Close() error {
	if c.release != nil {
		c.release()
	}
	return c.r.Close()
}

// Capabilities: the bridge honours port state and VLANs; IGMP snooping is
// bridge-wide. STP (version, per-port BPDU guard, path cost reported) is
// claimed only when the bridge runs under mstpd; a bridge with the kernel's
// STP off claims nothing, so the controller's STP settings are never pushed
// at it. DHCP guarding (UniFi's Rogue DHCP Server Detection) is claimed
// where the node has nft and the bridge is VLAN-aware (dhcpguard.go). No
// LAG/mirror/storm/FEC control.
func (c *Collector) Capabilities() devicemodel.Capabilities {
	c.mu.Lock()
	defer c.mu.Unlock()
	// LACP: an aggregate on the node's physical ports converts their bond
	// to 802.3ad through the Proxmox API (docs/drivers/proxmox.md §3b, untested live).
	caps := devicemodel.Capabilities{IGMPSnooping: true, LACP: true, AggregateSessions: 1, DHCPSnooping: c.guardable}
	if c.stpManaged {
		caps.STP, caps.BPDUGuard, caps.STPPortCost = true, true, true
	}
	return caps
}

// Collect runs the script and assembles the snapshot.
func (c *Collector) Collect(ctx context.Context) (*devicemodel.Snapshot, error) {
	out, err := c.r.Run(ctx, "bash -s -- "+shellQuote(c.Bridge), collectScript)
	if err != nil {
		return nil, err
	}
	snap, err := c.build(ctx, out, time.Now())
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	retags := c.pendingTags
	c.pendingTags = nil
	c.mu.Unlock()
	c.writeTags(ctx, retags)
	return snap, nil
}

// build is Collect without the transport (tests feed it fixture output).
func (c *Collector) build(ctx context.Context, out string, now time.Time) (*devicemodel.Snapshot, error) {
	sec := sections(out)
	if _, ok := sec["end"]; !ok {
		return nil, fmt.Errorf("proxmox: collector script did not run to completion (%d bytes)", len(out))
	}
	for _, need := range []string{"hostname", "links", "brlink", "vlan", "fdb", "bridge", "phys", "vmlist", "qemu", "lxc"} {
		if _, ok := sec[need]; !ok {
			return nil, fmt.Errorf("proxmox: collector output lacks section %q", need)
		}
	}
	// /etc/pve not mounted is not "no guests" (docs/drivers/proxmox-on-node.md §4.1).
	if strings.TrimSpace(sec["vmlist"]) == "" {
		return nil, errPmxcfsUnmounted
	}
	bridge := keyValues(sec["bridge"])
	if bridge["address"] == "" {
		return nil, fmt.Errorf("proxmox: bridge %s not found on the node", c.Bridge)
	}

	var links []ipLink
	var brlinks []ipLink
	var vlans []brVLANs
	var fdb []fdbEntry
	var vml vmList
	var lldp lldpJSON0
	var addrs []ipAddr
	var neigh []ipNeigh
	if err := decodeJSON("links", sec["links"], &links); err != nil {
		return nil, err
	}
	if err := decodeJSON("brlink", sec["brlink"], &brlinks); err != nil {
		return nil, err
	}
	if err := decodeJSON("vlan", sec["vlan"], &vlans); err != nil {
		return nil, err
	}
	if err := decodeJSON("fdb", sec["fdb"], &fdb); err != nil {
		return nil, err
	}
	if err := decodeJSON("vmlist", sec["vmlist"], &vml); err != nil {
		return nil, err
	}
	if err := crossCheckGuests(vml, sec["qemu"], sec["lxc"]); err != nil {
		return nil, err
	}
	if err := decodeJSON("addr", sec["addr"], &addrs); err != nil {
		return nil, err
	}
	if err := decodeJSON("neigh", sec["neigh"], &neigh); err != nil {
		return nil, err
	}
	if err := decodeJSON("lldp", sec["lldp"], &lldp); err != nil {
		c.warnOnce("lldp-parse", "lldpcli output not understood: %v", err)
	}
	var mstpBr []mstpBridge
	var mstpPorts []mstpPort
	if err := decodeJSON("mstpbridge", sec["mstpbridge"], &mstpBr); err != nil {
		c.warnOnce("mstp-parse", "mstpctl showbridge output not understood: %v", err)
	}
	if err := decodeJSON("mstpports", sec["mstpports"], &mstpPorts); err != nil {
		c.warnOnce("mstp-parse-ports", "mstpctl showportdetail output not understood: %v", err)
	}
	stpPortBy := map[string]mstpPort{}
	for _, p := range mstpPorts {
		stpPortBy[p.Port] = p
	}
	qemu, _ := parseGuestConfigs(sec["qemu"], "qemu")
	lxc, _ := parseGuestConfigs(sec["lxc"], "lxc")
	carrier := keyValues(sec["carrier"])
	bonds := parseBonding(sec["bonding"])
	hwmon := parseHwmon(sec["hwmon"])
	dmi := keyValues(sec["dmi"])
	guard, err := parseGuard(sec["dhcpguard"])
	if err != nil {
		c.warnOnce("guard-parse", "nft table bridge %s not understood: %v", guardTable, err)
	}
	blockBody, blockListed := sec["macblock"]
	block, err := parseBlock(blockBody, blockListed)
	if err != nil {
		c.warnOnce("block-parse", "nft table bridge %s not understood: %v", blockTable, err)
	}

	linkBy := map[string]ipLink{}
	for _, l := range links {
		linkBy[l.Ifname] = l
	}
	brBy := map[string]ipLink{}
	for _, l := range brlinks {
		brBy[l.Ifname] = l
	}
	vlanBy := map[string]brVLANs{}
	for _, v := range vlans {
		vlanBy[v.Ifname] = v
	}
	fdbBy := map[string][]fdbEntry{}
	for _, e := range fdb {
		fdbBy[e.Ifname] = append(fdbBy[e.Ifname], e)
	}
	neighbors := neighborsByInterface(lldp)
	hostname := strings.TrimSpace(sec["hostname"])
	// node is this node's name as /etc/pve/nodes/<name> spells it, the one
	// every guest's Node is compared with (here, tags.go, apply.go, lag.go).
	node := nodeName(hostname)

	// --- guest ports ---
	var nics, templates []guestNIC
	for _, n := range append(qemu, lxc...) {
		if n.Template {
			templates = append(templates, n) // not a port; its tags are cleaned (untagTemplates)
			continue
		}
		if n.Bridge != c.Bridge {
			continue
		}
		if c.NodeNumbering && n.Node != node {
			continue
		}
		nics = append(nics, n)
	}
	sort.Slice(nics, func(i, j int) bool {
		if nics[i].VMID != nics[j].VMID {
			return nics[i].VMID < nics[j].VMID
		}
		if nics[i].Kind != nics[j].Kind {
			return nics[i].Kind < nics[j].Kind
		}
		return nics[i].Index < nics[j].Index
	})
	perGuest := map[string]int{}
	for _, n := range nics {
		perGuest[fmt.Sprintf("%s/%d", n.Kind, n.VMID)]++
	}
	keys := make([]string, 0, len(nics))
	nicBy := map[string]guestNIC{}
	for _, n := range nics {
		keys = append(keys, n.Key())
		nicBy[n.Key()] = n
	}
	// The node's physical ports take the top slots; everything below them
	// is one pool for guests (nothing is reserved for NICs: an open slot is
	// an open slot, Clint 2026-09-20).
	phys := physicalMembers(sec["phys"], linkBy, bonds, c.Bridge)
	if len(phys) >= c.Ports {
		return nil, fmt.Errorf("proxmox: bridge %s has %d physical ports but ports=%d", c.Bridge, len(phys), c.Ports)
	}
	vmSlots := c.Ports - len(phys)
	if c.GuestPorts > 0 {
		if c.GuestPorts > vmSlots {
			return nil, fmt.Errorf("proxmox: guest_ports=%d leaves no room for bridge %s's %d physical ports above it (ports=%d)", c.GuestPorts, c.Bridge, len(phys), c.Ports)
		}
		vmSlots = c.GuestPorts
	}
	slotOf, retags := c.assignPorts(nics, node, vmSlots)
	retags = append(retags, c.untagTemplates(templates, node)...)
	keyOf := map[int]string{}
	for k, idx := range slotOf {
		keyOf[idx] = k
	}
	c.mu.Lock()
	c.pendingTags = retags
	c.mu.Unlock()

	ports := make([]devicemodel.Port, 0, c.Ports)
	var guardPorts []guardPort
	var macs []devicemodel.MACEntry
	vlanSet := map[int]bool{1: true}
	for idx := 1; idx <= vmSlots; idx++ {
		key, ok := keyOf[idx]
		if !ok {
			ports = append(ports, emptyPort(idx))
			continue
		}
		n := nicBy[key]
		p := guestPort(idx, n, perGuest[fmt.Sprintf("%s/%d", n.Kind, n.VMID)] > 1)
		if n.Tag > 0 {
			vlanSet[n.Tag] = true
		}
		for _, t := range n.Trunks {
			vlanSet[t] = true
		}
		if n.Node == node {
			if l, ok := linkBy[n.HostIface()]; ok {
				p.Interfaces = []string{n.HostIface()}
				p.Up = !n.LinkDown && l.hasFlag("UP")
				p.MTU = l.MTU
				p.Counters = countersOf(l)
				if p.Up {
					p.STPState = "forwarding"
				}
				if st := brBy[n.BridgeMember()].Linkinfo.InfoSlaveData.State; st != "" && p.Up {
					p.STPState = st
				}
				if st := brBy[n.BridgeMember()]; st.Ifname != "" {
					p.STPPathCost = st.Linkinfo.InfoSlaveData.Cost
				}
				if sp, ok := stpPortBy[n.BridgeMember()]; ok {
					applyMSTPPort(&p, sp)
				}
				p.Health.LinkChanges = carrierChanges(carrier, n.HostIface())
				if v, ok := vlanBy[n.BridgeMember()]; ok {
					p.VLAN = portVLANOf(v)
				}
				for _, e := range fdbBy[n.BridgeMember()] {
					m := macEntry(e, idx, now)
					p.MACs = append(p.MACs, m)
					macs = append(macs, m)
					vlanSet[e.VLAN] = true
				}
			}
		}
		if n.Node == node {
			// Stopped guests too: their interfaces get these names when
			// they start, and the rule is already there.
			gp := guardPort{Index: idx, Members: []string{n.HostIface(), fmt.Sprintf("fwpr%dp%d", n.VMID, n.Index)}, VLAN: p.VLAN}
			guardPorts = append(guardPorts, gp)
			p.Health.RogueDHCPDrops = guard.Drops[idx]
		}
		if !p.Up {
			p.SpeedMbps = 0
		}
		c.mu.Lock()
		c.remember(idx, p.Description)
		c.mu.Unlock()
		ports = append(ports, p)
	}

	// --- the uplinks: the top slots, filled from the last port down ---
	//
	// The node is the switch: same MAC, address and hostname (the bridge
	// interface is where the node's own stack sits, like a switch's
	// management interface). Its physical paths out are the last ports.
	_, ethBodies := subsections(sec["ethtool"])
	_, modBodies := subsections(sec["ethtoolm"])
	_, fecBodies := subsections(sec["ethtoolfec"])
	uplinkHint := 0
	hostMAC := strings.ToLower(bridge["address"])
	slotFor := func(i int) int { return c.Ports - i } // uplink i -> port index, from the last port down
	nicPorts := map[int]devicemodel.Port{}
	uplinkBy := map[int]uplink{}
	for i, u := range phys {
		uplinkBy[slotFor(i)] = u
		idx := slotFor(i)
		l := linkBy[u.Active]
		et := parseEthtool(ethBodies[u.Active])
		mod := parseEthtoolModule(modBodies[u.Active])
		p := physicalPort(idx, u, linkBy[u.Member], l, et, mod, brBy, vlanBy)
		if u.Unattached {
			p.Enabled = true // not under the switch: nothing has disabled it, it is just not linked
		}
		if sp, ok := stpPortBy[u.Member]; ok {
			applyMSTPPort(&p, sp)
			if u.Standby {
				p.STPState, p.STPRole = "blocking", "alternate"
			}
		}
		p.FEC = parseEthtoolFEC(fecBodies[u.Active])
		p.Health.LinkChanges = carrierChanges(carrier, u.Active)
		if nb, ok := neighbors[u.Active]; ok {
			nbc := nb
			p.Neighbor = &nbc
		}
		var learned []fdbEntry
		if u.First {
			learned = fdbBy[u.Member]
		}
		for _, e := range learned {
			m := macEntry(e, idx, now)
			p.MACs = append(p.MACs, m)
			macs = append(macs, m)
			vlanSet[e.VLAN] = true
		}
		if uplinkHint == 0 && p.Up && !u.Standby && !u.Unattached {
			uplinkHint = idx
		}
		nicPorts[idx] = p
	}
	if c.ManageLLDP {
		c.ensureLLDP(ctx, hostname, sec["lldpdconf"], attachedUplinks(phys), slotFor, hostMAC)
	}
	for idx := vmSlots + 1; idx <= c.Ports; idx++ {
		if p, ok := nicPorts[idx]; ok {
			ports = append(ports, p)
		} else {
			ports = append(ports, emptyPort(idx))
		}
	}

	// --- system ---
	sys := devicemodel.System{
		Vendor:   "Proxmox",
		Version:  pveVersion(sec["pveversion"]),
		Hostname: hostname,
		MAC:      hostMAC, // the node is the switch
	}
	sys.Model = "VE " + sys.Version
	if pn := dmi["product_name"]; pn != "" {
		sys.Model += " (" + strings.TrimSpace(dmi["sys_vendor"]+" "+pn) + ")"
	}
	if s := dmi["product_serial"]; s != "" && !strings.Contains(strings.ToLower(s), "not specified") && !strings.Contains(strings.ToLower(s), "to be filled") {
		sys.Serial = s
	}
	if f := strings.Fields(sec["uptime"]); len(f) > 0 {
		if secs, err := strconv.ParseFloat(f[0], 64); err == nil {
			sys.Uptime = time.Duration(secs * float64(time.Second))
		}
	}
	cpu := parseCPUTimes(sec["stat"])
	c.mu.Lock()
	if c.prevCPU.total > 0 && cpu.total > c.prevCPU.total {
		dt := float64(cpu.total - c.prevCPU.total)
		// The kernel's idle count can go back by a tick: a signed difference.
		di := float64(int64(cpu.idle - c.prevCPU.idle))
		sys.CPUPercent = float64(int(min(100, max(0, 100*(1-di/dt)))*10+0.5)) / 10
	}
	c.prevCPU = cpu
	c.mu.Unlock()
	mem := keyValues(strings.ReplaceAll(sec["meminfo"], ":", "="))
	sys.MemTotalKB = kb(mem["MemTotal"])
	sys.MemUsedKB = sys.MemTotalKB - kb(mem["MemAvailable"])
	sys.MemBufferKB = kb(mem["Buffers"]) + kb(mem["Cached"])
	applyHwmon(&sys, hwmon)
	stpOn := bridge["stp_state"] != "" && bridge["stp_state"] != "0"
	stpManaged := bridge["stp_state"] == "2" && len(mstpBr) > 0
	sys.STPMode = "disabled"
	if stpOn {
		sys.STPMode = "stp"
	}
	if n, err := strconv.Atoi(bridge["priority"]); err == nil {
		sys.STPPriority = n
	}
	stpVersion := ""
	if stpManaged {
		b := mstpBr[0]
		stpVersion = strings.ToLower(b.ForceProtocol)
		sys.STPMode = stpVersion
		if prio, _ := mstpID(b.BridgeID); prio > 0 {
			sys.STPPriority = prio
		}
		if _, root := mstpID(b.DesignatedRoot); root != "" && root != hostMAC {
			sys.STPRoot = root
		}
	}
	snoop := bridge["multicast_snooping"] == "1"
	sys.IGMPSnooping = map[int]bool{1: snoop}
	sys.DHCPSnooping = guard.Present
	// Reachability, for the controller to place the switch in a network:
	// the bridge's own addresses (netmask) and the neighbours it has
	// resolved (the gateway's MAC), plus the load averages for the graphs.
	for _, a := range addrs {
		for _, ai := range a.AddrInfo {
			if ai.Family == "inet" && ai.Scope == "global" {
				sys.Addresses = append(sys.Addresses, devicemodel.IfAddress{Iface: a.Ifname, IP: ai.Local, PrefixLen: ai.PrefixLen})
			}
		}
	}
	sys.ARP = map[string]string{}
	for _, n := range neigh {
		if n.LLAddr != "" && !strings.Contains(n.Dst, ":") {
			sys.ARP[n.Dst] = strings.ToLower(n.LLAddr)
		}
	}
	sys.LoadAvg = parseLoadAvg(sec["loadavg"])
	sys.NTPServers = ntpServers(sec["chrony"])
	if s := strings.TrimSpace(sec["ntpunifi"]); s != "" {
		sys.NTPServers = append(sys.NTPServers, ntpServers(s)...)
	}

	vlanIDs := make([]int, 0, len(vlanSet))
	for v := range vlanSet {
		if v > 0 {
			vlanIDs = append(vlanIDs, v)
		}
	}
	sort.Ints(vlanIDs)
	sort.Slice(macs, func(i, j int) bool { return macs[i].MAC < macs[j].MAC })

	for i := range ports {
		if ports[i].STPRole != "" {
			continue // from mstpd
		}
		switch {
		case !stpOn:
			ports[i].STPRole = "disabled" // no spanning tree on the bridge: what a switch reports for an STP-disabled port
		case ports[i].STPState == "forwarding":
			ports[i].STPRole = "designated"
		case ports[i].STPState == "blocking":
			ports[i].STPRole = "alternate"
		default:
			ports[i].STPRole = "disabled"
		}
	}
	if stpManaged {
		c.enforceSTP(ctx, hostname, ports, stpPortBy, sys.STPPriority)
	}
	snap := &devicemodel.Snapshot{TakenAt: now, System: sys, Ports: ports, MACTable: macs, VLANs: vlanIDs, UplinkHint: uplinkHint}
	c.mu.Lock()
	c.node = node
	c.last = snap
	c.nics = nicBy
	c.keyOf = keyOf
	c.bridgeVIDs = parseVLANRanges(strings.ReplaceAll(strings.TrimSpace(bridge["vids"]), " ", ";"))
	c.ntpManaged = strings.TrimSpace(sec["ntpunifi"])
	c.ntpOwn = ntpServers(sec["chrony"])
	c.snooping = snoop
	c.guardable = strings.TrimSpace(sec["nft"]) == "present" && bridge["vlan_filtering"] == "1"
	c.guard = guard
	c.nft = strings.TrimSpace(sec["nft"]) == "present"
	if block.Known {
		c.block = block
	}
	c.bridgeMAC = hostMAC
	c.guardPorts = guardPorts
	c.stpOn = stpOn
	c.mstpd = strings.TrimSpace(sec["mstpctl"]) == "present"
	c.stpManaged = stpManaged
	c.stpVersion = stpVersion
	c.stpPriority = sys.STPPriority
	c.stpPorts = stpPortBy
	c.uplinks = uplinkBy
	c.bondModes = map[string]string{}
	for _, b := range bonds {
		c.bondModes[b.Name] = b.Mode
	}
	c.mu.Unlock()
	return snap, nil
}

// applyMSTPPort fills a port's STP fields from mstpd's view of its member.
func applyMSTPPort(p *devicemodel.Port, sp mstpPort) {
	switch strings.ToLower(sp.State) {
	case "forwarding", "learning", "listening", "discarding", "disabled":
		p.STPState = strings.ToLower(sp.State)
		if p.STPState == "discarding" {
			p.STPState = "blocking" // the controller's vocabulary
		}
	}
	switch strings.ToLower(sp.Role) {
	case "root", "designated", "alternate", "backup", "disabled":
		p.STPRole = strings.ToLower(sp.Role)
	}
	if cost := atoiDefault(sp.ExternalPortCost); cost > 0 {
		p.STPPathCost = cost
	}
	p.BPDUGuard = sp.BPDUGuardPort == "yes"
	p.STPEdge = sp.OperEdgePort == "yes"
	p.Health.STPChanges = atoiDefault(sp.NumTransitionFwd) + atoiDefault(sp.NumTransitionBlk)
	if sp.BPDUGuardError == "yes" {
		p.Fault = "errdisabled: bpduguard"
	}
}

// enforceSTP keeps the two invariants a node under mstpd must hold whatever
// the controller says, written at runtime every poll (the interfaces-file
// attributes are the reboot baseline; mstpctl_treeprio there is known not
// to apply on Proxmox): the bridge priority stays at the maximum, 61440,
// so the node is never elected root, and every guest port is an edge
// port, so a starting guest forwards at once instead of waiting out the
// forward delay. Proxmox creates taps without either.
const nodeSTPPriority = 61440

func (c *Collector) enforceSTP(ctx context.Context, hostname string, ports []devicemodel.Port, stpPorts map[string]mstpPort, priority int) {
	var cmds []string
	if priority != nodeSTPPriority {
		cmds = append(cmds, fmt.Sprintf("settreeprio %s 0 %d", c.Bridge, mstpPriority(nodeSTPPriority)))
	}
	for _, p := range ports {
		if !strings.HasPrefix(p.IfName, "vm") && !strings.HasPrefix(p.IfName, "ct") {
			continue
		}
		for _, member := range guestMembers(p) {
			if sp, ok := stpPorts[member]; ok && sp.AdminEdgePort != "yes" {
				cmds = append(cmds, fmt.Sprintf("setportadminedge %s %s yes", c.Bridge, member))
			}
		}
	}
	if len(cmds) == 0 {
		return
	}
	c.Log.Printf("proxmox %s: mstpd: %s", hostname, strings.Join(cmds, "; "))
	if _, err := c.r.Run(ctx, "mstpctl -s", strings.Join(cmds, "\n")+"\n"); err != nil {
		c.warnOnce("mstp-enforce", "mstpctl: %v", err)
	}
}

// guestMembers is the bridge member behind a guest port: the fwpr side
// when the guest has the firewall, else its tap/veth.
func guestMembers(p devicemodel.Port) []string {
	var out []string
	for _, iface := range p.Interfaces {
		if strings.HasPrefix(iface, "tap") || strings.HasPrefix(iface, "veth") {
			id := strings.TrimLeft(iface, "tapveth")
			if i := strings.Index(id, "i"); i > 0 {
				out = append(out, iface, "fwpr"+id[:i]+"p"+id[i+1:])
			}
		}
	}
	return out
}

func (c *Collector) remember(idx int, label string) {
	if label == "" {
		return
	}
	for _, n := range c.knownNames[idx] {
		if n == label {
			return
		}
	}
	c.knownNames[idx] = append(c.knownNames[idx], label)
}

func (c *Collector) warnOnce(key, format string, args ...any) {
	c.mu.Lock()
	seen := c.warned[key]
	c.warned[key] = true
	c.mu.Unlock()
	if !seen {
		c.Log.Printf("proxmox: "+format, args...)
	}
}

// emptyPort is a slot with nothing assigned: an empty cage, reported
// disabled — nothing can be cabled into it; a guest or a NIC takes it
// through Proxmox, and then the port is seeded from its own state (Clint,
// 2026-09-20: "when there's no VM attached shouldn't they be disabled?").
func emptyPort(idx int) devicemodel.Port {
	return devicemodel.Port{Index: idx, Media: devicemodel.MediaQSFP28, Lanes: 1, Enabled: false, AutoNeg: true,
		VLAN: devicemodel.PortVLAN{Mode: "trunk", NativeVLAN: 1, AllowAll: true}}
}

// guestPort is the static part of a guest NIC's port: what is known from
// the config alone, before the node's live interface (if any) is applied.
// Speed is what a guest can push across the bridge, not the 10 Mb/s the
// kernel prints for a tap: virtio (and vmxnet3) are memory-bound, so they
// are shown as 100G ports on a 100G switch; emulated NICs get their
// nominal speed.
func guestPort(idx int, n guestNIC, multi bool) devicemodel.Port {
	speed := guestSpeed(n)
	ifname := fmt.Sprintf("vm%d-net%d", n.VMID, n.Index)
	if n.Kind == "lxc" {
		ifname = fmt.Sprintf("ct%d-net%d", n.VMID, n.Index)
	}
	p := devicemodel.Port{
		Index: idx, IfName: ifname, Description: guestLabel(n, multi), Name: guestLabel(n, multi),
		Media: devicemodel.MediaQSFP28, Lanes: 1, Present: true, Enabled: !n.LinkDown,
		SpeedMbps: speed, FullDuplex: true, AutoNeg: true, SpeedCaps: []int{speed},
		STPState: "disabled", MTU: n.MTU,
		VLAN: vlanFromConfig(n),
	}
	if p.MTU == 0 {
		p.MTU = 1500
	}
	return p
}

// guestSpeed is the one speed a guest NIC's port offers (guestPort).
func guestSpeed(n guestNIC) int {
	switch n.Model {
	case "e1000", "e1000e":
		return 1000
	case "rtl8139", "ne2k_pci", "pcnet":
		return 100
	}
	return 100000
}

// vlanFromConfig is the 802.1Q state a NIC's tag/trunks options mean on a
// VLAN-aware bridge: no tag and no trunks = every VLAN tagged with 1
// untagged; tag=X alone = access on X; trunks = those VLANs tagged.
func vlanFromConfig(n guestNIC) devicemodel.PortVLAN {
	v := devicemodel.PortVLAN{Mode: "trunk", NativeVLAN: 1}
	if n.Tag > 0 {
		v.NativeVLAN = n.Tag
	}
	switch {
	case n.Tag > 0 && len(n.Trunks) == 0:
		v.Mode = "access"
	case n.Tag == 0 && len(n.Trunks) == 0:
		v.AllowAll = true
	default:
		v.Allowed = uniqueSorted(append(append([]int(nil), n.Trunks...), v.NativeVLAN))
	}
	return v
}

// portVLANOf reads the live `bridge vlan` state of a bridge member.
func portVLANOf(v brVLANs) devicemodel.PortVLAN {
	out := devicemodel.PortVLAN{Mode: "trunk", NativeVLAN: 1}
	var allowed []int
	count := 0
	for _, e := range v.VLANs {
		end := e.VLANEnd
		if end == 0 {
			end = e.VLAN
		}
		native := false
		for _, f := range e.Flags {
			if f == "PVID" {
				native = true
			}
		}
		if native {
			out.NativeVLAN = e.VLAN
		}
		count += end - e.VLAN + 1
		for x := e.VLAN; x <= end; x++ {
			allowed = append(allowed, x)
		}
	}
	switch {
	case count >= 4000:
		out.AllowAll = true
	case count <= 1:
		out.Mode = "access"
	default:
		out.Allowed = uniqueSorted(allowed)
	}
	return out
}

func countersOf(l ipLink) devicemodel.Counters {
	return devicemodel.Counters{
		RxBytes: l.Stats64.Rx.Bytes, TxBytes: l.Stats64.Tx.Bytes,
		RxPackets: l.Stats64.Rx.Packets, TxPackets: l.Stats64.Tx.Packets,
		RxErrors: l.Stats64.Rx.Errors, TxErrors: l.Stats64.Tx.Errors,
		RxDropped: l.Stats64.Rx.Dropped, TxDropped: l.Stats64.Tx.Dropped,
		RxMulticast: l.Stats64.Rx.Multicast,
	}
}

// carrierChanges turns one interface's line of the `carrier` section
// ("<carrier_changes> <carrier_up_count> <carrier_down_count> <carrier>")
// into PortHealth.LinkChanges: the transitions of a link that started down,
// so that half of it is the real drop count.
//
// carrier_changes is the kernel's up count plus its down count, and both
// include whatever the NIC driver did between registering the interface and
// its first link: a driver that turns the carrier off after registering
// (bond, bridge, veth, virtio_net, e1000e; mlx5 does it before) counts a
// drop that never happened. Every real drop ends an up period, so the
// drops are the up count less the one still running; that holds for any
// driver (docs/drivers/proxmox.md §2, Link drops). A line with one field
// (an older collect script) or without an up count (a kernel before 4.16)
// keeps carrier_changes as it is. An interface that is admin down has no
// readable carrier ("-") and counts as down.
func carrierChanges(carrier map[string]string, name string) uint64 {
	f := strings.Fields(carrier[name])
	if len(f) == 0 {
		return 0
	}
	changes, _ := strconv.ParseUint(f[0], 10, 64)
	if len(f) < 4 {
		return changes
	}
	ups, err := strconv.ParseUint(f[1], 10, 64)
	if err != nil {
		return changes
	}
	if f[3] != "1" {
		return 2 * ups
	}
	if ups == 0 {
		return 1 // up and never counted a rise (a tap: tun never moves its carrier)
	}
	return 2*(ups-1) + 1
}

// macEntry is one FDB entry. The kernel's `updated` is the seconds since
// the entry was last refreshed by a frame, so it gives LastSeen; the FDB
// keeps no learn time, which the loop's tracker supplies
// (docs/mac-table-times.md §5.3).
func macEntry(e fdbEntry, idx int, now time.Time) devicemodel.MACEntry {
	return devicemodel.MACEntry{MAC: strings.ToLower(e.MAC), VLAN: e.VLAN, PortIndex: idx, LastSeen: now.Add(-time.Duration(e.Updated) * time.Second)}
}

// uplink is one physical port of the node, at the top of the port range:
//
//   - a NIC in the bridge: itself;
//   - a bond: one port per slave, named "<bond>-<n>" ("bond0-1", "bond0-2"),
//     each with its own link, speed, optic and LLDP neighbour. For an
//     LACP (802.3ad) or balance-* bond the members form a LAG, the way
//     UniFi shows an aggregate; for an active-backup (or other failover)
//     bond they do not: the active slave forwards and the standby shows
//     link-up but blocking, the bond stays a bond until it is converted
//     (Clint, 2026-09-20);
//   - a VLAN device on any of those (bond0.10 as the bridge port): the
//     device underneath.
//
// Member is the bridge port the slave belongs to (what `bridge vlan`/fdb
// key on); Active is the NIC whose speed, optic and LLDP neighbour the port
// reports; Ifaces are the NICs lldpd names with this port's number.
type uplink struct {
	Name    string   // the port's name
	Member  string   // the bridge member this belongs to (bond, NIC or VLAN device)
	Ifaces  []string // the NICs behind it
	Active  string   // the NIC carrying traffic now
	LAG     string   // aggregate name when the port is one member of a LAG
	First   bool     // first port of its member: carries the member's MAC table
	Standby bool     // a failover bond's inactive slave: linked, not forwarding
	// Unattached: a physical NIC that is on the box but under neither the
	// bridge nor a bond of the bridge's. Shown as a port with no link, not
	// as disabled (Clint, 2026-09-20: "unifi could later enable those or
	// add them to a lacp … that doesn't mean they're not on the box").
	Unattached bool
}

// attachedUplinks is the prefix of phys that is under the bridge (the
// unattached NICs come last, so their slots are unchanged).
func attachedUplinks(phys []uplink) []uplink {
	n := 0
	for n < len(phys) && !phys[n].Unattached {
		n++
	}
	return phys[:n]
}

// physicalMembers lists the bridge's uplink ports in kernel order.
func physicalMembers(physBody string, linkBy map[string]ipLink, bonds []bond, bridge string) []uplink {
	isPhys := map[string]bool{}
	for _, line := range strings.Split(physBody, "\n") {
		if f := strings.Fields(line); len(f) > 0 {
			isPhys[f[0]] = true
		}
	}
	bondBy := map[string]bond{}
	for _, b := range bonds {
		bondBy[b.Name] = b
	}
	var members []ipLink
	for _, l := range linkBy {
		if l.Master == bridge {
			members = append(members, l)
		}
	}
	sort.Slice(members, func(i, j int) bool { return members[i].Ifindex < members[j].Ifindex })
	var out []uplink
	used := map[string]bool{}
	for _, m := range members {
		// A VLAN (or macvlan) device rides on its parent: look through it.
		lower := m.Ifname
		for hops := 0; hops < 4; hops++ {
			l, ok := linkBy[lower]
			if !ok || l.Link == "" || (l.Linkinfo.InfoKind != "vlan" && l.Linkinfo.InfoKind != "macvlan") {
				break
			}
			lower = l.Link
		}
		if b, ok := bondBy[lower]; ok {
			var slaves []string
			for _, sl := range b.Slaves {
				slaves = append(slaves, sl.Name)
			}
			if len(slaves) == 0 {
				continue
			}
			lag := strings.Contains(b.Mode, "802.3ad") || strings.Contains(b.Mode, "balance") || strings.Contains(b.Mode, "broadcast")
			active := b.ActiveSlave
			if active == "" {
				active = slaves[0]
			}
			for i, sl := range slaves {
				used[sl] = true
				u := uplink{Name: fmt.Sprintf("%s-%d", m.Ifname, i+1), Member: m.Ifname, Ifaces: []string{sl}, Active: sl, First: i == 0}
				if lag {
					u.LAG = b.Name
				} else {
					u.Standby = sl != active
					u.First = sl == active // the MAC table belongs to the slave carrying traffic
				}
				out = append(out, u)
			}
			continue
		}
		if isPhys[lower] {
			used[lower] = true
			out = append(out, uplink{Name: m.Ifname, Member: m.Ifname, Ifaces: []string{lower}, Active: lower, First: true})
		}
	}
	// Every other physical NIC on the box, after the attached ones so the
	// attached keep their ports: shown with no link, never the uplink.
	var spare []ipLink
	for name := range isPhys {
		if l, ok := linkBy[name]; ok && !used[name] {
			spare = append(spare, l)
		}
	}
	sort.Slice(spare, func(i, j int) bool { return spare[i].Ifindex < spare[j].Ifindex })
	for _, l := range spare {
		out = append(out, uplink{Name: l.Ifname, Member: l.Ifname, Ifaces: []string{l.Ifname}, Active: l.Ifname, Unattached: true})
	}
	return out
}

// complianceText is ethtool's "Transceiver type" wording as a real switch
// reports a module's compliance: without ethtool's category prefix
// ("100G Ethernet: ", "10G Ethernet: ", "Extended: ") and cut at 32
// characters, where a real switch cuts the same field
// (docs/wire-shapes.md §8). Nothing matches on it; it is display text.
func complianceText(s string) string {
	if _, rest, ok := strings.Cut(s, ": "); ok {
		s = rest
	}
	if r := []rune(s); len(r) > 32 {
		s = string(r[:32])
	}
	return s
}

// physicalPort renders one uplink: link state and counters from the bridge
// member (the bond, or the NIC), speed/optic/capabilities from the active NIC.
func physicalPort(idx int, u uplink, member, active ipLink, et ethtoolInfo, mod ethtoolModule, brBy map[string]ipLink, vlanBy map[string]brVLANs) devicemodel.Port {
	stats := member
	if len(u.Ifaces) == 1 && u.Ifaces[0] != u.Member {
		stats = active // a bond slave reports its own link and counters
	}
	p := devicemodel.Port{
		Index: idx, IfName: u.Name, Interfaces: u.Ifaces, Name: u.Name, Lanes: 1,
		Enabled: stats.hasFlag("UP"), Up: stats.hasFlag("LOWER_UP") && active.hasFlag("LOWER_UP"), MTU: member.MTU,
		Counters: countersOf(stats), AutoNeg: et.Autoneg, SpeedCaps: et.Speeds, FECCapable: et.FEC,
		FullDuplex: strings.EqualFold(et.Duplex, "Full"), SpeedMbps: et.Speed,
		STPState: "disabled",
	}
	p.Media, p.Present = mediaOf(et, mod)
	if mod.Present {
		p.Optic = &devicemodel.Optic{Vendor: mod.Vendor, Part: mod.Part, Serial: mod.Serial, MediaType: complianceText(mod.Type),
			TempC: mod.TempC, VoltageV: mod.VoltageV, HasDOM: mod.HasDOM}
	}
	if u.LAG != "" {
		p.LAG = u.LAG
		p.LAGID = 1
	}
	if p.Up {
		p.STPState = "forwarding"
		if st := brBy[u.Member].Linkinfo.InfoSlaveData.State; st != "" {
			p.STPState = st
		}
		if u.Standby {
			p.STPState = "blocking" // linked, carrying nothing: the bond's standby path
		}
	}
	if b := brBy[u.Member]; b.Ifname != "" {
		p.STPPathCost = b.Linkinfo.InfoSlaveData.Cost
	}
	if v, ok := vlanBy[u.Member]; ok {
		p.VLAN = portVLANOf(v)
	} else {
		p.VLAN = devicemodel.PortVLAN{Mode: "trunk", NativeVLAN: 1, AllowAll: true}
	}
	if !p.Up {
		p.SpeedMbps = 0
	}
	return p
}

// mediaOf classifies a NIC: the transceiver's own identifier when a module
// answers, else the port type and the fastest supported mode.
func mediaOf(et ethtoolInfo, mod ethtoolModule) (devicemodel.Media, bool) {
	top := 0
	if len(et.Speeds) > 0 {
		top = et.Speeds[len(et.Speeds)-1]
	}
	if mod.Present {
		switch {
		case strings.HasPrefix(mod.Identifier, "QSFP28"), strings.HasPrefix(mod.Identifier, "QSFP-DD"):
			return devicemodel.MediaQSFP28, true
		case strings.HasPrefix(mod.Identifier, "QSFP"):
			return devicemodel.MediaQSFPPlus, true
		case top >= 25000:
			return devicemodel.MediaSFP28, true
		case top >= 10000:
			return devicemodel.MediaSFPPlus, true
		default:
			return devicemodel.MediaSFP, true
		}
	}
	if strings.Contains(et.Port, "Twisted Pair") || strings.Contains(et.Port, "TP") {
		switch {
		case top >= 10000:
			return devicemodel.MediaCopper10G, true
		case top >= 2500:
			return devicemodel.MediaCopper2G5, true
		default:
			return devicemodel.MediaCopper1G, true
		}
	}
	switch {
	case top >= 100000:
		return devicemodel.MediaQSFP28, false
	case top >= 40000:
		return devicemodel.MediaQSFPPlus, false
	case top >= 25000:
		return devicemodel.MediaSFP28, false
	case top >= 10000:
		return devicemodel.MediaSFPPlus, false
	case top > 0:
		return devicemodel.MediaSFP, false
	}
	return devicemodel.MediaUnknown, false
}

// neighborsByInterface flattens lldpd's json0 output.
func neighborsByInterface(l lldpJSON0) map[string]devicemodel.Neighbor {
	out := map[string]devicemodel.Neighbor{}
	for _, top := range l.LLDP {
		for _, iface := range top.Interface {
			var n devicemodel.Neighbor
			for _, ch := range iface.Chassis {
				for _, id := range ch.ID {
					n.ChassisID = id.Value
				}
				for _, v := range ch.Name {
					n.SystemName = v.Value
				}
				for _, v := range ch.Descr {
					n.SystemDesc = v.Value
				}
				for _, v := range ch.MgmtIP {
					if n.ManagementIP == "" && !strings.Contains(v.Value, ":") {
						n.ManagementIP = v.Value
					}
				}
				for _, cp := range ch.Capability {
					switch cp.Type {
					case "Bridge":
						n.IsBridge = n.IsBridge || cp.Enabled
					case "Router":
						n.IsRouter = n.IsRouter || cp.Enabled
					}
				}
			}
			for _, port := range iface.Port {
				for _, id := range port.ID {
					n.PortID = id.Value
				}
				for _, v := range port.Descr {
					n.PortDescription = v.Value
				}
			}
			if n.ChassisID != "" {
				out[iface.Name] = n
			}
		}
	}
	return out
}

// applyHwmon fills temperature and fans: the CPU package sensor (coretemp /
// k10temp) is the switch temperature; a chip with fanN_input rows (Dell's
// dell_smm, most board sensors) gives the fans, as percent of fanN_max.
func applyHwmon(sys *devicemodel.System, chips []hwmonChip) {
	for _, ch := range chips {
		switch ch.Name {
		case "coretemp", "k10temp", "zenpower", "cpu_thermal":
			if t, ok := ch.float("temp1_input", 1000); ok {
				if !sys.HasTemperature || t > sys.TemperatureC { // the hotter of two sockets
					sys.TemperatureC, sys.HasTemperature = t, true
				}
				if max, ok := ch.float("temp1_max", 1000); ok && max > 0 && t >= max {
					sys.Overheating = true
				} else if crit, ok := ch.float("temp1_crit", 1000); ok && crit > 0 && t >= crit {
					sys.Overheating = true
				}
			}
		}
	}
	if !sys.HasTemperature {
		for _, ch := range chips {
			if ch.Name == "nvme" {
				continue
			}
			if t, ok := ch.float("temp1_input", 1000); ok {
				sys.TemperatureC, sys.HasTemperature = t, true
				break
			}
		}
	}
	for _, ch := range chips {
		for i := 1; i <= 16; i++ {
			rpm, ok := ch.float(fmt.Sprintf("fan%d_input", i), 1)
			if !ok {
				continue
			}
			f := devicemodel.Fan{Label: fmt.Sprintf("Fan%d", i), OK: rpm > 0} // the ECS's own form
			if l := ch.Values[fmt.Sprintf("fan%d_label", i)]; l != "" {
				f.Label = l
			}
			if max, ok := ch.float(fmt.Sprintf("fan%d_max", i), 1); ok && max > 0 {
				f.SpeedPct = int(rpm/max*100 + 0.5)
			} else if rpm > 0 {
				f.SpeedPct = int(rpm / 60) // no maximum known: a rough percent
			}
			if f.SpeedPct > 100 {
				f.SpeedPct = 100
			}
			sys.Fans = append(sys.Fans, f)
		}
	}
}

func pveVersion(s string) string {
	// "pve-manager/9.1.6/71482d1833ded40a (running kernel: ...)"
	f := strings.Split(strings.TrimSpace(s), "/")
	if len(f) >= 2 {
		return f[1]
	}
	return strings.TrimSpace(s)
}

func kb(s string) uint64 {
	n, _ := strconv.ParseUint(strings.TrimSuffix(strings.TrimSpace(s), " kB"), 10, 64)
	return n
}

func ntpServers(body string) []string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && (f[0] == "server" || f[0] == "pool") {
			out = append(out, f[1])
		}
	}
	return out
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// lldpdConfig is the lldpd configuration this switch needs on its node:
// announce only on each uplink's active NIC (with both slaves of an
// active-backup bond announcing, the controller drew the nodes under the
// backup link's switch), with the bridge MAC as chassis ID (lldpd would
// otherwise pick some other NIC's) and the uplink's port number as port
// ID on every NIC behind it, so a failover keeps the same port.
func lldpdConfig(phys []uplink, slotFor func(int) int, devMAC string) (config string, announce []string) {
	if len(phys) == 0 {
		return "", nil
	}
	var b strings.Builder
	b.WriteString("# managed by disunified: this node's bridge as a UniFi switch\n")
	for _, u := range phys {
		if !u.Standby {
			announce = append(announce, u.Active)
		}
	}
	fmt.Fprintf(&b, "configure system interface pattern %s\n", strings.Join(announce, ","))
	fmt.Fprintf(&b, "configure system chassisid %s\n", devMAC)
	b.WriteString("configure lldp portidsubtype ifname\n")
	for i, u := range phys {
		for _, n := range u.Ifaces {
			fmt.Fprintf(&b, "configure ports %s lldp portidsubtype local \"Port %d\"\n", n, slotFor(i))
			fmt.Fprintf(&b, "configure ports %s lldp portdescription \"%s\"\n", n, u.Name)
		}
	}
	// LACP members each announce their own port; an active-backup bond
	// announces on its active slave only (see above).
	return b.String(), announce
}

// ensureLLDP writes the lldpd config and restarts lldpd when the node's
// differs; a node without lldpd gets one warning naming the package.
func (c *Collector) ensureLLDP(ctx context.Context, node, section string, phys []uplink, slotFor func(int) int, devMAC string) {
	present, current, _ := strings.Cut(section, "\n")
	if strings.TrimSpace(present) != "present" {
		c.warnOnce("lldpd-missing", "lldpd is not installed on %s: the controller cannot place this switch in the topology without it (apt-get install lldpd; the bridge configures it)", node)
		return
	}
	want, announce := lldpdConfig(phys, slotFor, devMAC)
	if want == "" || (strings.TrimSpace(current) == strings.TrimSpace(want) && !c.lldpdRetry) {
		return
	}
	c.Log.Printf("proxmox %s: configuring lldpd (chassis %s, announcing on %s as Port %d)", node, devMAC, strings.Join(announce, ","), slotFor(0))
	cmd := "install -m 644 /dev/stdin /etc/lldpd.d/disunified.conf && systemctl restart lldpd"
	_, err := c.r.Run(ctx, cmd, want)
	c.lldpdRetry = err != nil // the file may be right and lldpd still on the old one
	if err != nil {
		c.warnOnce("lldpd-write", "configuring lldpd failed: %v", err)
	}
}
