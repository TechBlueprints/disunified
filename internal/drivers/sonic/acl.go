package sonic

import (
	"context"
	"fmt"
	"net"
	"reflect"
	"sort"
	"strconv"
	"strings"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/TechBlueprints/disunified/internal/sshrun"
)

// DHCP guarding and the controller's IP ACL rules (docs/drivers/sonic.md
// §11.7.5). Each is an L3 ACL table of the driver's own, bound ingress to
// every front-panel port and PortChannel: DUI_DHCP_GUARD while snooping is
// on and a guard applies, DUI_IP_ACL while a rule does. Tables go through
// `config acl add table` / `remove table` -- never `config acl update`,
// whose acl-loader adds a rule dropping all IPv4 to every ingress L3 table
// it loads (UniFi's ACLs are default-allow). Rules are a diff of the
// ACL_RULE|DUI_* hashes, written into CONFIG_DB, and orchagent's verdict on
// each is read back from STATE_DB on the next collect. Nothing else in
// ACL_* is read or touched. The controller's MAC rules go into an L2 table
// of the driver's own, DUI_MAC_ACL, on an image whose orchagent has the L2
// table type (the image kit's sonic-swss 0003, §11.7.8); the stock
// orchagent has none (§11.7.4) and they are refused there.

const (
	guardTable  = "DUI_DHCP_GUARD"
	ipACLTable  = "DUI_IP_ACL"
	macACLTable = "DUI_MAC_ACL"
	aclType     = "L3"
	macACLType  = "L2"
	aclStage    = "ingress"

	// ipACLRules is how many IP rules the driver claims
	// (max_custom_ip_acls): the one table holds them with room to spare
	// (§11.7.5; CRM's per-table entry counters on the switch are the
	// authority once the table exists).
	ipACLRules = 128
	// ipACLTop: the controller's rule N is RULE_N at priority ipACLTop-N
	// (a higher priority is matched first).
	ipACLTop = 9999
	// macACLRules is how many MAC rules the driver claims
	// (max_custom_mac_acls) where the image has the L2 table type: like
	// the IP rules, a quarter of the entries CRM gives one table
	// (§11.7.8). The controller's MAC rule N is RULE_N at macACLTop-N, as
	// the ECS numbers them.
	macACLRules = 128
	macACLTop   = 9999
	// guardForward / guardDrop: a trusted server's replies are forwarded
	// above the drop of every other reply on its VLAN. Rules of one
	// priority never overlap (one VLAN, one server each).
	guardForward = 9000
	guardDrop    = 8000
)

// macACLCheckCommand finds the image kit's sonic-swss 0003 in the running
// orchagent: its SRC_MAC/DST_MAC parser's refusal text, which no other
// orchagent carries. Read-only, in the swss container (the bridge user is
// in the docker group on SONiC); prints how many lines hold it, 0 without.
const macACLCheckCommand = "docker exec swss grep -c -a -F 'expected <mac> or <mac>/<mask>' /usr/bin/orchagent || true"

// checkMACACL runs macACLCheckCommand once, where the collector reads the
// ACL tables at all, and logs the answer.
func (c *Collector) checkMACACL(ctx context.Context) {
	c.mu.Lock()
	acl := c.state != nil && c.state.aclKnown
	c.mu.Unlock()
	if !acl {
		return
	}
	out, err := c.run(ctx, macACLCheckCommand, "")
	l2 := err == nil && atoi(strings.TrimSpace(out)) > 0
	c.mu.Lock()
	c.macACL = l2
	c.mu.Unlock()
	if l2 {
		c.Log.Printf("sonic: orchagent has the L2 ACL table type: MAC ACL rules claimed (%d), written to %s", macACLRules, macACLTable)
	} else {
		c.Log.Printf("sonic: orchagent has no L2 ACL table type (the image kit's sonic-swss 0003): MAC ACL rules not claimed")
	}
}

// tableType is the ACL table type each of the driver's tables has. The
// guard's is its own (ACL_TABLE_TYPE, of the same name): L3's fields plus
// the ingress port its counted rules match (acl_count.go).
func tableType(name string) string {
	switch name {
	case macACLTable:
		return macACLType
	case guardTable:
		return guardTable
	}
	return aclType
}

// aclTable is an ACL_TABLE entry: its type, stage and the ports it is
// bound to (the CLI stores them in set order, so compared as a set).
type aclTable struct {
	typ, stage string
	ports      map[string]bool
}

func parseACLTable(f map[string]string) aclTable {
	t := aclTable{typ: f["type"], stage: f["stage"], ports: map[string]bool{}}
	for _, p := range strings.Split(f["ports@"], ",") {
		if p = strings.TrimSpace(p); p != "" {
			t.ports[p] = true
		}
	}
	return t
}

func (t aclTable) clone() aclTable {
	t.ports = copySet(t.ports)
	return t
}

// aclWant is the controller's intent from the last ApplyDevice: each
// managed table's rules by name (an empty map: the table goes). A table
// absent from the map is left as it is.
type aclWant map[string]map[string]map[string]string

// aclSet records the intent of a push (ApplyDevice). The rules depend on
// the switch's VLANs, which EnsureVLANs settles before ApplyDevice runs;
// the ports they bind to are worked out at every apply.
func (c *Collector) aclSet(d devicemodel.DeviceDesired, st *swState) {
	dd := d
	c.mu.Lock()
	c.aclFrom = &dd // re-derived when a VLAN is deleted (vlan_prune.go)
	c.mu.Unlock()
	want := aclWant{}
	var notes []string
	note := func(format string, args ...any) { notes = append(notes, fmt.Sprintf(format, args...)) }
	if d.DHCPSnooping != nil {
		want[guardTable] = map[string]map[string]string{}
		if *d.DHCPSnooping {
			want[guardTable] = c.guardRules(d.DHCPGuards, st, note)
		}
	}
	if d.IPACLSet {
		rules, why := ipRules(d.IPACLs)
		if why == "" {
			c.mu.Lock()
			from, to := c.sshFrom, c.sshTo
			c.mu.Unlock()
			flow := sshFlow(from)
			if c.Probe != nil || (from == "" && c.ProbeAddr != "") {
				flow = controllerFlow(c.ProbeAddr)
			}
			dial := []string{to}
			if to == "" {
				dial = dialAddrs(c.CurrentAddress())
			}
			why = cutsManagement(d.IPACLs, flow, dial)
		}
		if why != "" {
			note("IP ACL rules: %s; the switch's rules are left as they are", why)
		} else {
			want[ipACLTable] = rules
		}
	}
	// Isolated routed networks (l3.go) are rules of the IP table, below
	// the controller's own: they go in only beside a translated rule set.
	c.mu.Lock()
	l3 := c.l3
	c.mu.Unlock()
	if l3 != nil {
		if iso := c.isolationRules(*l3, st); len(iso) > 0 {
			if rules, ok := want[ipACLTable]; ok {
				for k, r := range iso {
					rules[k] = r
				}
			} else {
				note("Isolate Network: the IP ACL rules are held, so the isolation of %d routed network(s) is not written either", len(iso))
			}
		}
	}
	if d.MACACLSet || d.BlockedSet {
		c.mu.Lock()
		l2 := c.macACL
		c.mu.Unlock()
		switch {
		case !l2:
			if d.MACACLSet && len(d.MACACLs) > 0 {
				note("MAC ACL rules (%d): this image's orchagent has no L2 table type and no outer-MAC match (the image kit's sonic-swss 0003, docs/drivers/sonic.md §11.7.8); not written", len(d.MACACLs))
			}
			if d.BlockedSet && len(d.BlockedClients) > 0 {
				note("blocked clients (%d): this image's orchagent has no L2 table type and no outer-MAC match (the image kit's sonic-swss 0003, docs/drivers/sonic.md §11.33); not written", len(d.BlockedClients))
			}
		default:
			// One table, two owners: the controller's MAC rules (RULE_N)
			// and its blocked clients (MB_<mac>, §11.33), each kept as the
			// switch has it when its half is held or not yet known.
			have := map[string]map[string]string{}
			if st != nil {
				have = st.rulesOf(macACLTable)
			}
			rules := map[string]map[string]string{}
			keep := func(block bool) {
				for name, f := range have {
					if isBlockRule(name) == block {
						rules[name] = copyFields(f)
					}
				}
			}
			if d.MACACLSet {
				ops, why := macRules(d.MACACLs, c.NativeVLAN)
				if why == "" {
					why = cutsManagementMAC(d.MACACLs, c.NativeVLAN, c.mgmtL2())
				}
				if why != "" {
					note("MAC ACL rules: %s; the switch's rules are left as they are", why)
					keep(false)
				} else {
					for k, r := range ops {
						rules[k] = r
					}
				}
			} else {
				keep(false)
			}
			if d.BlockedSet {
				for k, r := range blockRules(d.BlockedClients, c.mgmtL2(), note) {
					rules[k] = r
				}
			} else {
				keep(true)
			}
			want[macACLTable] = rules
		}
	}
	for _, n := range notes {
		c.warnOnce("acl: "+n, "%s", n)
	}
	c.mu.Lock()
	c.acl = want
	c.mu.Unlock()
}

// guardRules are DUI_DHCP_GUARD's rules: for each guarded VLAN a FORWARD
// of DHCP replies (UDP 67 -> 68) from each trusted server, V<v>_S<k>, and a
// DROP of every other reply on it, V<v>_DROP. v is UniFi's VLAN; the match
// is the switch's (VLAN 1 is Vlan<native_vlan>). A VLAN the switch does
// not carry gets no rules.
func (c *Collector) guardRules(guards []devicemodel.DHCPGuard, st *swState, note func(string, ...any)) map[string]map[string]string {
	rules := map[string]map[string]string{}
	servers := map[int][]string{}
	var vlans []int
	for _, g := range guards {
		ip := net.ParseIP(strings.TrimSpace(g.Server)).To4()
		if ip == nil {
			note("DHCP guard: server %q on VLAN %d is not an IPv4 address; skipped", g.Server, g.VLAN)
			continue
		}
		if _, seen := servers[g.VLAN]; !seen {
			vlans = append(vlans, g.VLAN)
		}
		if !containsString(servers[g.VLAN], ip.String()) {
			servers[g.VLAN] = append(servers[g.VLAN], ip.String())
		}
	}
	for _, v := range vlans {
		sv := v
		switch {
		case v == 1:
			sv = c.NativeVLAN
		case v == c.NativeVLAN:
			note("DHCP guard: VLAN %d is this switch's native_vlan (UniFi's VLAN 1 is Vlan%d here); not guarded", v, c.NativeVLAN)
			continue
		}
		if !st.vlans[sv] {
			continue
		}
		dhcp := func(prio int, action string) map[string]string {
			return map[string]string{
				"PRIORITY": strconv.Itoa(prio), "PACKET_ACTION": action, "VLAN_ID": strconv.Itoa(sv),
				"IP_PROTOCOL": "17", "L4_SRC_PORT": "67", "L4_DST_PORT": "68",
			}
		}
		for k, s := range servers[v] {
			r := dhcp(guardForward, "FORWARD")
			r["SRC_IP"] = s + "/32"
			rules[fmt.Sprintf("V%d_S%d", v, k+1)] = r
		}
		rules[fmt.Sprintf("V%d_DROP", v)] = dhcp(guardDrop, "DROP")
	}
	return rules
}

func containsString(list []string, v string) bool {
	for _, x := range list {
		if x == v {
			return true
		}
	}
	return false
}

// ipRules are DUI_IP_ACL's rules: the controller's rule N is RULE_N at
// priority ipACLTop-N. A rule the table cannot express holds the whole set
// (why != ""): the rules are ordered, and leaving one out changes what the
// others match.
func ipRules(acls []devicemodel.IPACL) (map[string]map[string]string, string) {
	if len(acls) > ipACLRules {
		return nil, fmt.Sprintf("%d rules, more than the %d this switch claims", len(acls), ipACLRules)
	}
	rules := map[string]map[string]string{}
	for i, a := range acls {
		n := i + 1
		r := map[string]string{"PRIORITY": strconv.Itoa(ipACLTop - n), "PACKET_ACTION": "DROP"}
		if a.Permit {
			r["PACKET_ACTION"] = "FORWARD"
		}
		switch a.Protocol {
		case "":
			r["IP_TYPE"] = "IPV4ANY"
		case "tcp":
			r["IP_PROTOCOL"] = "6"
		case "udp":
			r["IP_PROTOCOL"] = "17"
		default:
			return nil, fmt.Sprintf("rule %d (%q): protocol %q", n, a.Name, a.Protocol)
		}
		for _, end := range []struct {
			side string
			e    devicemodel.IPACLEnd
		}{{"SRC", a.Src}, {"DST", a.Dst}} {
			if end.e.CIDR != "" {
				ip, _, err := net.ParseCIDR(end.e.CIDR)
				if err != nil || ip.To4() == nil {
					return nil, fmt.Sprintf("rule %d (%q): %q is not an IPv4 prefix", n, a.Name, end.e.CIDR)
				}
				r[end.side+"_IP"] = end.e.CIDR
			}
			ports := end.e.Port != 0 || end.e.PortMin != 0 || end.e.PortMax != 0
			if ports && a.Protocol == "" {
				return nil, fmt.Sprintf("rule %d (%q): a port on a rule for every protocol", n, a.Name)
			}
			switch {
			case end.e.Port != 0 && (end.e.PortMin != 0 || end.e.PortMax != 0):
				return nil, fmt.Sprintf("rule %d (%q): a port and a port range on one side", n, a.Name)
			case end.e.Port != 0:
				if end.e.Port < 1 || end.e.Port > 65535 {
					return nil, fmt.Sprintf("rule %d (%q): port %d", n, a.Name, end.e.Port)
				}
				r["L4_"+end.side+"_PORT"] = strconv.Itoa(end.e.Port)
			case ports:
				if end.e.PortMin < 1 || end.e.PortMax > 65535 || end.e.PortMin > end.e.PortMax {
					return nil, fmt.Sprintf("rule %d (%q): port range %d-%d", n, a.Name, end.e.PortMin, end.e.PortMax)
				}
				r["L4_"+end.side+"_PORT_RANGE"] = fmt.Sprintf("%d-%d", end.e.PortMin, end.e.PortMax)
			}
		}
		rules["RULE_"+strconv.Itoa(n)] = r
	}
	return rules, ""
}

// macRules are DUI_MAC_ACL's rules: the controller's rule N is RULE_N at
// priority macACLTop-N, matching its VLAN (UniFi's VLAN 1 is
// Vlan<native_vlan>) and each side's MAC under its mask, written
// <mac>/<mask> as sonic-acl.yang and the ECS write them; an Any side is no
// match. As with the IP rules, one rule the table cannot express holds the
// set.
func macRules(acls []devicemodel.MACACL, native int) (map[string]map[string]string, string) {
	if len(acls) > macACLRules {
		return nil, fmt.Sprintf("%d rules, more than the %d this switch claims", len(acls), macACLRules)
	}
	rules := map[string]map[string]string{}
	for i, a := range acls {
		n := i + 1
		r := map[string]string{"PRIORITY": strconv.Itoa(macACLTop - n), "PACKET_ACTION": "DROP"}
		if a.Permit {
			r["PACKET_ACTION"] = "FORWARD"
		}
		v := a.VLAN
		switch {
		case v == 1:
			v = native
		case v == native:
			return nil, fmt.Sprintf("rule %d (%q): VLAN %d is this switch's native_vlan (UniFi's VLAN 1 is Vlan%d here)", n, a.Name, a.VLAN, native)
		case v < 1 || v > 4094:
			return nil, fmt.Sprintf("rule %d (%q): VLAN %d", n, a.Name, a.VLAN)
		}
		r["VLAN_ID"] = strconv.Itoa(v)
		for _, end := range []struct {
			side string
			e    devicemodel.MACACLEnd
		}{{"SRC", a.Src}, {"DST", a.Dst}} {
			if end.e.MAC == "" {
				continue
			}
			mac, mask, err := macAndMask(end.e)
			if err != nil {
				return nil, fmt.Sprintf("rule %d (%q): %v", n, a.Name, err)
			}
			r[end.side+"_MAC"] = mac.String() + "/" + mask.String()
		}
		rules["RULE_"+strconv.Itoa(n)] = r
	}
	return rules, ""
}

// macAndMask parses one side of a MAC rule; no mask is an exact match.
func macAndMask(e devicemodel.MACACLEnd) (net.HardwareAddr, net.HardwareAddr, error) {
	mac, err := net.ParseMAC(e.MAC)
	if err != nil || len(mac) != 6 {
		return nil, nil, fmt.Errorf("%q is not a MAC address", e.MAC)
	}
	mask := net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	if e.Mask != "" {
		if mask, err = net.ParseMAC(e.Mask); err != nil || len(mask) != 6 {
			return nil, nil, fmt.Errorf("%q is not a MAC mask", e.Mask)
		}
	}
	return mac, mask, nil
}

// macCovers says whether a rule side matches mac ("" side = any).
func macCovers(e devicemodel.MACACLEnd, mac net.HardwareAddr) bool {
	if e.MAC == "" {
		return true
	}
	m, mask, err := macAndMask(e)
	if err != nil {
		return false
	}
	for i := range m {
		if m[i]&mask[i] != mac[i]&mask[i] {
			return false
		}
	}
	return true
}

// l2Path is how the switch's management traffic looks at layer 2: the
// SONiC VLAN its address is on (0: not on a VLAN, so no VLAN_ID rule can
// match it; -1: unknown, every VLAN counts), the MACs that traffic arrives
// from (the gateway, and the far end itself where the switch has resolved
// it; none = unknown) and the destinations it arrives on (the switch's own
// MAC, and broadcast for ARP).
type l2Path struct {
	vlan        int
	peers, dsts []net.HardwareAddr
}

// mgmtL2 is the l2Path from the last collect.
func (c *Collector) mgmtL2() l2Path {
	c.mu.Lock()
	snap, from := c.last, c.sshFrom
	c.mu.Unlock()
	if from == "" {
		from = c.probeHost()
	}
	var p l2Path
	if snap == nil {
		return l2Path{vlan: -1}
	}
	sys := snap.System
	if len(sys.Addresses) == 0 {
		p.vlan = -1 // nothing known: every VLAN may carry it
	} else if v, ok := strings.CutPrefix(sys.Addresses[0].Iface, "Vlan"); ok {
		p.vlan = atoi(v)
	}
	add := func(list *[]net.HardwareAddr, s string) {
		if hw, err := net.ParseMAC(s); err == nil && len(hw) == 6 {
			for _, x := range *list {
				if x.String() == hw.String() {
					return
				}
			}
			*list = append(*list, hw)
		}
	}
	add(&p.peers, sys.GatewayMAC)
	add(&p.peers, sys.ARP[from])
	add(&p.dsts, sys.MAC)
	add(&p.dsts, "ff:ff:ff:ff:ff:ff")
	return p
}

// cutsManagementMAC is cutsManagement for MAC rules: a Block on the VLAN
// the switch's address is on that matches frames from the gateway (or the
// far end) to the switch's MAC or broadcast would cut the switch off from
// the bridge and the controller -- and from the push that would remove the
// rule again. The first rule that matches decides; with no peer known,
// every source counts and an Allow counts only with source Any.
func cutsManagementMAC(acls []devicemodel.MACACL, native int, p l2Path) string {
	if p.vlan == 0 {
		return ""
	}
	peers := p.peers
	unknown := len(peers) == 0
	if unknown {
		peers = []net.HardwareAddr{nil}
	}
	dsts := p.dsts
	if len(dsts) == 0 {
		dsts = []net.HardwareAddr{{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}}
	}
	for _, src := range peers {
		for _, dst := range dsts {
			for i, a := range acls {
				v := a.VLAN
				if v == 1 {
					v = native
				}
				if p.vlan > 0 && v != p.vlan {
					continue
				}
				if !macCovers(a.Dst, dst) {
					continue
				}
				if src != nil && !macCovers(a.Src, src) {
					continue
				}
				if a.Permit {
					if src != nil || a.Src.MAC == "" {
						break // the first match decides: this Allow lets it in
					}
					continue
				}
				what := "the switch's management traffic"
				if src != nil {
					what = "frames from " + src.String()
				}
				return fmt.Sprintf("rule %d (%q) would block %s to %s on VLAN %d, the switch's management VLAN, on every port, the uplink included", i+1, a.Name, what, dst, a.VLAN)
			}
		}
	}
	return ""
}

// mgmtPort is the port the bridge reaches the switch on (SSH).
const mgmtPort = 22

// ports is a TCP port range.
type ports struct{ lo, hi int }

// anyLocalPort is where either end's own connections start from: Linux's
// range, and the one macOS adds to it.
var anyLocalPort = ports{32768, 65535}

// mgmtFlow is the traffic the bridge cannot do without, as it enters the
// switch: TCP from a host and port ("" = unknown: any) to the switch's own
// address, what naming it for the log.
type mgmtFlow struct {
	from     string
	src, dst ports
	what     string
}

// sshFlow is the bridge's SSH to the switch, from its own address as the
// switch sees it.
func sshFlow(from string) mgmtFlow {
	return mgmtFlow{from, anyLocalPort, ports{mgmtPort, mgmtPort}, fmt.Sprintf("the bridge's SSH to this switch (TCP %d)", mgmtPort)}
}

// controllerFlow is the controller's answers to a bridge that runs on the
// switch: from the controller's host:port to whatever port the bridge opened.
// Nothing there uses SSH.
func controllerFlow(addr string) mgmtFlow {
	host, port, _ := net.SplitHostPort(addr)
	src := ports{1, 65535}
	if p, err := strconv.Atoi(port); err == nil {
		src = ports{p, p}
	}
	return mgmtFlow{host, src, anyLocalPort, "the controller's answers to the bridge on this switch"}
}

// cutsManagement says which rule would drop the traffic f at the switch,
// "" if none would. The rules bind ingress to every port, the uplink
// included, so such a Block would cut the switch off from the bridge -- and
// from the push that would remove the rule again (the DX010 has one link and
// no console, docs/drivers/sonic.md §11.3). Such a set is held, like an
// untranslatable one. An earlier Allow makes a later Block harmless only if it
// covers all of f; a Block counts if it meets any of it, but for one that
// names a single port of a whole range.
func cutsManagement(acls []devicemodel.IPACL, f mgmtFlow, dial []string) string {
	peer := net.ParseIP(f.from).To4()
	holds := func(cidr string, ip net.IP) bool {
		if cidr == "" {
			return true
		}
		_, n, err := net.ParseCIDR(cidr)
		return err == nil && n.Contains(ip)
	}
	span := func(e devicemodel.IPACLEnd) ports {
		switch {
		case e.Port != 0:
			return ports{e.Port, e.Port}
		case e.PortMin != 0 || e.PortMax != 0:
			return ports{e.PortMin, e.PortMax}
		}
		return ports{0, 65535}
	}
	all := func(e devicemodel.IPACLEnd, p ports) bool { s := span(e); return s.lo <= p.lo && p.hi <= s.hi }
	some := func(e devicemodel.IPACLEnd, p ports) bool {
		s := span(e)
		return s.lo <= p.hi && p.lo <= s.hi && (s.lo != s.hi || p.lo == p.hi)
	}
	for _, addr := range dial {
		ip := net.ParseIP(addr).To4()
		if ip == nil {
			continue
		}
		for i, a := range acls {
			if a.Protocol != "" && a.Protocol != "tcp" {
				continue
			}
			if !holds(a.Dst.CIDR, ip) || (peer != nil && !holds(a.Src.CIDR, peer)) {
				continue
			}
			if a.Permit {
				if (peer != nil || a.Src.CIDR == "") && all(a.Src, f.src) && all(a.Dst, f.dst) {
					break // the first match decides: this Allow lets it in
				}
				continue
			}
			if some(a.Src, f.src) && some(a.Dst, f.dst) {
				return fmt.Sprintf("rule %d (%q) would block %s at %s on every port, the uplink included", i+1, a.Name, f.what, ip)
			}
		}
	}
	return ""
}

// aclPorts are the interfaces an ACL table binds to, as the CLI allows them
// (sonic-utilities' get_acl_bound_ports): every port that is not a
// PortChannel member, and every PortChannel that has members. orchagent
// refuses to bind a member.
func aclPorts(st *swState) map[string]bool {
	out := map[string]bool{}
	members := map[string]bool{}
	for pc, ms := range st.lags {
		if len(ms) > 0 {
			out[pc] = true
		}
		for m := range ms {
			members[m] = true
		}
	}
	for p := range st.port {
		if !members[p] {
			out[p] = true
		}
	}
	return out
}

// sortIfnames orders interface names by prefix, then number: Ethernet0,
// Ethernet4, ..., Ethernet124, PortChannel1.
func sortIfnames(set map[string]bool) []string {
	out := make([]string, 0, len(set))
	for n := range set {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool {
		pi, ni := splitIfname(out[i])
		pj, nj := splitIfname(out[j])
		if pi != pj {
			return pi < pj
		}
		if ni != nj {
			return ni < nj
		}
		return out[i] < out[j]
	})
	return out
}

func splitIfname(s string) (string, int) {
	i := len(s)
	for i > 0 && s[i-1] >= '0' && s[i-1] <= '9' {
		i--
	}
	n, _ := strconv.Atoi(s[i:])
	return s[:i], n
}

// rulesOf are a table's rules in the state, by rule name.
func (s *swState) rulesOf(table string) map[string]map[string]string {
	out := map[string]map[string]string{}
	for k, f := range s.aclRules {
		if t, r, ok := strings.Cut(k, "|"); ok && t == table {
			out[r] = f
		}
	}
	return out
}

// byPriority orders a table's rule names, highest priority first (ties by
// name).
func byPriority(rules map[string]map[string]string) []string {
	out := make([]string, 0, len(rules))
	for n := range rules {
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool {
		pi, pj := atoi(rules[out[i]]["PRIORITY"]), atoi(rules[out[j]]["PRIORITY"])
		if pi != pj {
			return pi > pj
		}
		return out[i] < out[j]
	})
	return out
}

func ruleKey(table, rule string) string { return "ACL_RULE|" + table + "|" + rule }

// hsetRule is the CONFIG_DB write of one rule, its fields in name order.
func hsetRule(table, rule string, f map[string]string) string {
	keys := make([]string, 0, len(f))
	for k := range f {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("sonic-db-cli CONFIG_DB hset " + sshrun.ShellQuote(ruleKey(table, rule)))
	for _, k := range keys {
		b.WriteString(" " + k + " " + sshrun.ShellQuote(f[k]))
	}
	return b.String()
}

// placeholderTable is a portless L3 row for an absent table: it binds
// nothing (orchagent creates the table and no port group) and stands
// there only while the orphan rules it names are deleted.
func placeholderTable(table string) string {
	return "sonic-db-cli CONFIG_DB hset " + sshrun.ShellQuote("ACL_TABLE|"+table) + " type L3 stage " + aclStage + " policy_desc " + sshrun.ShellQuote("disunified placeholder")
}

func delRule(table, rule string) string {
	return "sonic-db-cli CONFIG_DB del " + sshrun.ShellQuote(ruleKey(table, rule))
}

// aclUnbind rewrites each table that binds one of ifaces without them,
// inside the port batch: before those lanes join a PortChannel (`config
// portchannel member add` refuses a bound port; the PortChannel itself is
// bound after the batch, applyACL), and before a PortChannel is deleted
// (`config portchannel del` leaves a table naming it, sonic.md §11.25).
// why says which, for the notes; replace names what takes each one's
// place in a table that is not the driver's (below).
//
// A table that is not the driver's (an operator's, or a DUI_ name of
// another shape) is UniFi's to override only as far as the controller's
// aggregate reaches (§11.25.4): the aggregate wins, so the interfaces
// leave the table's ports@ -- the one field written, its type, stage,
// description and rules stay -- and replace's names take their place, so
// the operator's rule stays on the same traffic: a joining lane's
// PortChannel, a deleted PortChannel's former members. A table left
// with no port loses the field, the state SONiC's own `config interface
// breakout -f` leaves (config_mgmt deletes the leaf-list value). Each such
// rewrite is noted.
func (pl *plan) aclUnbind(idx int, ifaces []string, why string, replace map[string][]string) {
	gone := map[string]bool{}
	for _, i := range ifaces {
		gone[i] = true
	}
	tables := make([]string, 0, len(pl.sim.aclTables))
	for t := range pl.sim.aclTables {
		tables = append(tables, t)
	}
	sort.Strings(tables)
	for _, t := range tables {
		cur := pl.sim.aclTables[t]
		keep := map[string]bool{}
		var left []string
		for p := range cur.ports {
			if gone[p] {
				left = append(left, p)
			} else {
				keep[p] = true
			}
		}
		if len(left) == 0 {
			continue
		}
		sort.Strings(left)
		if cur.typ != tableType(t) || cur.stage != aclStage || !strings.HasPrefix(t, "DUI_") {
			for _, p := range left {
				for _, r := range replace[p] {
					keep[r] = true
				}
			}
			name, typ, stage, bound := t, cur.typ, cur.stage, copySet(keep)
			key := sshrun.ShellQuote("ACL_TABLE|" + name)
			cmd := "sonic-db-cli CONFIG_DB hdel " + key + " 'ports@'"
			now := "no port"
			if len(bound) > 0 {
				now = strings.Join(sortIfnames(bound), ",")
				cmd = "sonic-db-cli CONFIG_DB hset " + key + " 'ports@' " + sshrun.ShellQuote(now)
			}
			pl.add(idx, cmd, func(s *swState) {
				s.aclTables[name] = aclTable{typ: typ, stage: stage, ports: copySet(bound)}
			})
			pl.note("ACL table %s (%s %s) is not the driver's: %s, which %s, taken out of its ports (now %s); its rules are left as they are", t, cur.typ, cur.stage, strings.Join(left, ","), why, now)
			continue
		}
		if len(keep) == 0 {
			pl.note("ACL table %s binds only ports that %s; cannot be rebound to nothing, left alone", t, why)
			continue
		}
		name, bound, typ := t, keep, tableType(t)
		pl.add(idx, "config acl add table "+name+" "+typ+" -p "+strings.Join(sortIfnames(keep), ",")+" -s "+aclStage, func(s *swState) {
			s.aclTables[name] = aclTable{typ: typ, stage: aclStage, ports: copySet(bound)}
		})
	}
}

// applyACL brings the driver's ACL tables in line with the last intent:
// ApplyDevice runs it for a push, ApplyPorts again once ports may have
// changed (a breakout's new ports, a PortChannel's members). A table that
// goes loses its rules first; a table that stays is (re)bound before its
// rules change; within a table stale rules go lowest priority first and
// new or changed ones are written highest first, so a guard's FORWARD
// never trails its DROP. A changed rule is deleted and written again
// (orchagent re-creates a rule from the whole hash).
func (c *Collector) applyACL(ctx context.Context) (int, error) {
	n, err := c.applyACLTables(ctx)
	if err != nil {
		return n, err
	}
	// The kernel mirror follows the tables as they now are (acl_cpu.go):
	// not a setting of the controller's, so not counted.
	c.mu.Lock()
	st := c.state
	c.mu.Unlock()
	if _, err := c.applyCPU(ctx, st); err != nil {
		return n, err
	}
	if _, err := c.applyBlockKernel(ctx, st); err != nil {
		return n, err
	}
	return n, nil
}

// applyACLTables is applyACL's chip half: the driver's ACL tables and
// rules in CONFIG_DB.
func (c *Collector) applyACLTables(ctx context.Context) (int, error) {
	c.mu.Lock()
	st, want := c.state, c.acl
	c.mu.Unlock()
	if st == nil || len(want) == 0 {
		return 0, nil
	}
	if !st.aclKnown {
		for _, rules := range want {
			if len(rules) > 0 {
				c.warnOnce("acl unknown", "sonic: DHCP guarding or ACL rules requested, but the collector reported no ACL tables (an older collect.py); not written")
				break
			}
		}
		return 0, nil
	}
	sim := st.clone()
	var ops []deviceOp
	add := func(cmd string, eff func(*swState)) {
		ops = append(ops, deviceOp{cmd: "sudo " + cmd, logged: "sudo " + cmd, effect: eff})
		eff(sim)
	}
	dropRules := func(table string, names []string) {
		for i := len(names) - 1; i >= 0; i-- {
			r := names[i]
			add(delRule(table, r), func(s *swState) { delete(s.aclRules, table+"|"+r) })
		}
	}
	tables := make([]string, 0, len(want))
	for t := range want {
		tables = append(tables, t)
	}
	sort.Strings(tables)
	ports := aclPorts(sim)
	plist := strings.Join(sortIfnames(ports), ",")
	changed := map[string]bool{}
	written := map[string]int{}
	for _, t := range tables {
		rules := want[t]
		if t == guardTable {
			// The counted per-port DROPs follow the ports as they are now
			// (a breakout earlier in this cycle changed them).
			rules = withPortCounts(rules, sim, func(format string, args ...any) {
				n := fmt.Sprintf(format, args...)
				c.warnOnce("acl: "+n, "sonic: %s", n)
			})
		}
		written[t] = len(rules)
		cur, exists := sim.aclTables[t]
		have := sim.rulesOf(t)
		typ := tableType(t)
		typeOK := t != guardTable || reflect.DeepEqual(sim.gc.types[typ], guardType)
		ours := exists && cur.typ == typ && cur.stage == aclStage && typeOK
		if len(rules) == 0 || (exists && !ours) {
			// The table goes (or is not the driver's shape): its rules first.
			if !exists && len(have) > 0 {
				// Rules with no table (a hand test's, or left by an older
				// build): caclmgrd looks up the table of every ACL_RULE
				// event and dies when it is absent, so the deletes need a
				// table to find. A portless placeholder row, removed after
				// them (§11.7.10).
				name := t
				add(placeholderTable(name), func(s *swState) { s.aclTables[name] = aclTable{typ: "L3", stage: aclStage} })
				exists = true
			}
			dropRules(t, byPriority(have))
			if exists {
				name := t
				add("config acl remove table "+name, func(s *swState) { delete(s.aclTables, name) })
			}
			if len(rules) == 0 && t == guardTable && sim.gc.types[typ] != nil {
				// The guard's type goes after the table that used it.
				name := typ
				add(delType(name), func(s *swState) { delete(s.gc.types, name) })
			}
			changed[t] = changed[t] || len(have) > 0 || exists
			if len(rules) == 0 {
				continue
			}
			have, exists = map[string]map[string]string{}, false
		}
		if len(ports) == 0 {
			c.warnOnce("acl no ports", "sonic: no port to bind %s to; not written", t)
			continue
		}
		if !typeOK {
			// The type comes before the table that names it; one that is not
			// the guard's (an earlier build's) is replaced whole.
			name := typ
			if sim.gc.types[name] != nil {
				add(delType(name), func(s *swState) { delete(s.gc.types, name) })
			}
			add(hsetType(name, guardType), func(s *swState) { s.gc.types[name] = copyFields(guardType) })
			changed[t] = true
		}
		if !exists || !equalSets(cur.ports, ports) {
			name, bound := t, copySet(ports)
			add("config acl add table "+name+" "+typ+" -p "+plist+" -s "+aclStage, func(s *swState) {
				s.aclTables[name] = aclTable{typ: typ, stage: aclStage, ports: copySet(bound)}
			})
			changed[t] = true
		}
		var stale []string
		for _, r := range byPriority(have) {
			if _, keep := rules[r]; !keep {
				stale = append(stale, r)
			}
		}
		dropRules(t, stale)
		// A counted rule orchagent refused (Inactive: its port was not
		// created yet when the rule arrived, and aclorch never retries) is
		// written again now that the port is known.
		same := func(r string, f map[string]string) bool {
			old, ok := have[r]
			return ok && reflect.DeepEqual(old, f) && !(isCountedRule(f) && sim.aclStatus[t+"|"+r] == "Inactive")
		}
		for _, r := range byPriority(rules) {
			f := rules[r]
			_, ok := have[r]
			if same(r, f) {
				continue
			}
			table, rule, fields := t, r, copyFields(f)
			if ok {
				add(delRule(table, rule), func(s *swState) { delete(s.aclRules, table+"|"+rule) })
			}
			add(hsetRule(table, rule, fields), func(s *swState) { s.aclRules[table+"|"+rule] = copyFields(fields) })
		}
		changed[t] = changed[t] || len(stale) > 0
		for r, f := range rules {
			if !same(r, f) {
				changed[t] = true
			}
		}
		if t == guardTable && sim.gc.flexACL != "enable" {
			// The counted rules' counters reach COUNTERS_DB only while
			// orchagent polls ACL counters (off on the image); this is the
			// field `counterpoll acl enable` writes. Left on afterwards.
			add("sonic-db-cli CONFIG_DB hset "+sshrun.ShellQuote(flexACLKey)+" FLEX_COUNTER_STATUS enable", func(s *swState) { s.gc.flexACL = "enable" })
			changed[t] = true
		}
	}
	if len(ops) == 0 {
		return 0, nil
	}
	cmds := make([]string, 0, len(ops)+1)
	for _, o := range ops {
		cmds = append(cmds, o.cmd)
	}
	cmds = append(cmds, "sudo config save -y")
	var summary []string
	for _, t := range tables {
		if changed[t] {
			summary = append(summary, fmt.Sprintf("%s %d rules", t, written[t]))
		}
	}
	c.Log.Printf("sonic apply acl (%s): %s", strings.Join(summary, ", "), strings.Join(cmds, " ; "))
	if err := c.runBatch(ctx, cmds); err != nil {
		return 0, fmt.Errorf("sonic apply acl: %w", err)
	}
	c.mu.Lock()
	if c.state == st {
		c.state = sim
	}
	c.aclWritten = true
	c.mu.Unlock()
	return len(summary), nil
}

// verifyACL reports orchagent's verdict on the driver's tables and rules
// (STATE_DB), read by the collect after a write: a table or rule that is
// not Active is logged once per status, and the first collect after a
// write logs the tally with CRM's ACL counters (the entry capacity).
func (c *Collector) verifyACL(st *swState) {
	if st == nil || !st.aclKnown {
		return
	}
	c.mu.Lock()
	written := c.aclWritten
	c.aclWritten = false
	c.mu.Unlock()
	names := make([]string, 0, len(st.aclTables))
	for t := range st.aclTables {
		if strings.HasPrefix(t, "DUI_") {
			names = append(names, t) // an operator's table is not ours to judge
		}
	}
	sort.Strings(names)
	var tally []string
	for _, t := range names {
		if s := st.aclStatus[t]; s != "Active" {
			c.warnOnce("acl status "+t+" "+s, "sonic: ACL table %s is %s in orchagent (STATE_DB ACL_TABLE_TABLE), not Active", t, statusWord(s))
		}
		rules := st.rulesOf(t)
		active := 0
		for _, r := range byPriority(rules) {
			s := st.aclStatus[t+"|"+r]
			if s == "Active" {
				active++
				continue
			}
			c.warnOnce("acl status "+t+"|"+r+" "+s, "sonic: ACL rule %s|%s is %s in orchagent (STATE_DB ACL_RULE_TABLE), not Active: %s", t, r, statusWord(s), pyDict(rules[r]))
		}
		tally = append(tally, fmt.Sprintf("%s %d of %d rules active", t, active, len(rules)))
	}
	for _, n := range guardCountNotes(st) {
		c.warnOnce("acl count: "+n, "sonic: %s", n)
	}
	if !written {
		return
	}
	if len(tally) == 0 {
		tally = append(tally, "no tables")
	}
	c.Log.Printf("sonic: acl: %s; CRM %s", strings.Join(tally, ", "), crmACL(st.aclCRM))
}

func statusWord(s string) string {
	if s == "" {
		return "without a verdict"
	}
	return s
}

// crmACL summarises CRM's ACL counters: the ingress tables used and free
// per bind point, and each table's entries used and available.
func crmACL(t table) string {
	var parts []string
	for _, bp := range []string{"PORT", "LAG"} {
		if f, ok := t["CRM:ACL_STATS:INGRESS:"+bp]; ok {
			parts = append(parts, fmt.Sprintf("ingress %s tables %s used, %s free", bp, f["crm_stats_acl_table_used"], f["crm_stats_acl_table_available"]))
		}
	}
	keys := make([]string, 0, len(t))
	for k := range t {
		if strings.HasPrefix(k, "CRM:ACL_TABLE_STATS:") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		f := t[k]
		parts = append(parts, fmt.Sprintf("table %s entries %s used, %s available", strings.TrimPrefix(k, "CRM:ACL_TABLE_STATS:"), f["crm_stats_acl_entry_used"], f["crm_stats_acl_entry_available"]))
	}
	if len(parts) == 0 {
		return "counters not reported"
	}
	return strings.Join(parts, "; ")
}
