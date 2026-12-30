package sonic

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/TechBlueprints/disunified/internal/sshrun"
)

// Dynamic port breakout (docs/drivers/sonic.md §7.1, §7.5). UniFi asks for
// a split or a join as a speed on the cage (lane 1); SONiC changes the
// cage's mode with `config interface breakout <parent> <mode>`, the modes
// coming from the platform's platform.json (the DX010: 1x100G[40G], 2x50G,
// 4x25G[10G]). The parent port is replaced by child ports that keep its
// `index`, so the read side folds them into one cage as before.
//
// Built from the SONiC source (sonic-utilities config/main.py `breakout`,
// sonic-config-engine portconfig.py `BreakoutCfg.get_config`) and tested
// against the DX010's platform.json; hardware-untested (the VS has no
// platform.json and refuses breakout).

// platformPort is one parent port of platform.json's interfaces block, as
// collect.py prints it.
type platformPort struct {
	Index         string              `json:"index"` // "2,2,2,2": one per serdes lane
	Lanes         string              `json:"lanes"` // "69,70,71,72"
	BreakoutModes map[string][]string `json:"breakout_modes"`
}

// parsePlatform reads the platform_json section: "no" (absent), the old
// "yes" form (present, nothing read), or the reduced interfaces block.
func parsePlatform(body string) (present bool, ports map[string]platformPort) {
	body = strings.TrimSpace(body)
	switch {
	case body == "yes":
		return true, nil
	case strings.HasPrefix(body, "{"):
		var m map[string]platformPort
		if err := json.Unmarshal([]byte(body), &m); err != nil || len(m) == 0 {
			return true, nil
		}
		return true, m
	}
	return false, nil
}

// cageIndex is the front-panel index a parent port's lanes share.
func (pp platformPort) cageIndex() int {
	first, _, _ := strings.Cut(pp.Index, ",")
	return atoi(first)
}

func (pp platformPort) lanes() []string {
	var out []string
	for _, l := range strings.Split(pp.Lanes, ",") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func (pp platformPort) indexes() []string {
	var out []string
	for _, l := range strings.Split(pp.Index, ",") {
		out = append(out, strings.TrimSpace(l))
	}
	return out
}

// brkMode is one breakout mode: "4x25G[10G]" is 4 ports at 25G by default,
// 10G allowed too; "(n)" would assign n of the cage's lanes.
type brkMode struct {
	name     string
	ports    int
	def      int   // Mb/s
	speeds   []int // def first, then the bracketed alternatives
	assigned int   // lanes used; 0 = all of them
}

var brkModeRe = regexp.MustCompile(`^(\d{1,6})x(\d{1,6}G?)(\[([0-9G,]*)\])?(\((\d{1,6})\))?$`)

// parseMode reads a single-entry mode ("1x100G[40G]", "2x50G"). Combined
// modes ("2x25G(2)+1x50G(2)") are not offered: no platform this driver
// knows has them, and UniFi's one speed per cage cannot name one.
func parseMode(name string) (brkMode, bool) {
	m := brkModeRe.FindStringSubmatch(strings.TrimSpace(name))
	if m == nil {
		return brkMode{}, false
	}
	speed := func(s string) int {
		s = strings.TrimSpace(s)
		if strings.HasSuffix(s, "G") {
			return atoi(strings.TrimSuffix(s, "G")) * 1000
		}
		return atoi(s) // portconfig.py: a bare number is Mb/s
	}
	md := brkMode{name: name, ports: atoi(m[1]), def: speed(m[2]), assigned: atoi(m[6])}
	if md.ports <= 0 || md.def <= 0 {
		return brkMode{}, false
	}
	md.speeds = []int{md.def}
	for _, s := range strings.Split(m[4], ",") {
		if v := speed(s); v > 0 && !containsInt(md.speeds, v) {
			md.speeds = append(md.speeds, v)
		}
	}
	return md, true
}

// modes lists the parent's breakout modes, fewest ports first (a stable
// order: platform.json's own order is lost in JSON decoding).
func (pp platformPort) modes() []brkMode {
	var out []brkMode
	for name := range pp.BreakoutModes {
		if m, ok := parseMode(name); ok {
			out = append(out, m)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ports != out[j].ports {
			return out[i].ports < out[j].ports
		}
		return out[i].name < out[j].name
	})
	return out
}

// speeds is every speed any of the cage's modes runs: what the cage is
// claimed to support, so the controller lets the operator split and join.
func (pp platformPort) speeds() []int {
	var out []int
	for _, m := range pp.modes() {
		out = mergeSpeeds(out, m.speeds)
	}
	return out
}

// childPort is one PORT entry a breakout creates.
type childPort struct {
	name   string
	fields map[string]string
}

// children is SONiC's BreakoutCfg.get_config: the ports a mode makes of a
// parent. Names count up from the parent's number by lane (Ethernet4 in
// 4x25G is Ethernet4..7, in 2x50G Ethernet4 and Ethernet6), each takes its
// share of the lanes, the alias from platform.json's list, the mode's
// default speed and the parent's index; RS-FEC where a lane runs 50G+.
func (pp platformPort) children(parent string, m brkMode) ([]childPort, error) {
	lanes, idx := pp.lanes(), pp.indexes()
	assigned := m.assigned
	if assigned == 0 {
		assigned = len(lanes)
	}
	if assigned > len(lanes) || m.ports == 0 || assigned%m.ports != 0 {
		return nil, fmt.Errorf("mode %s does not fit %d lanes", m.name, len(lanes))
	}
	aliases := pp.BreakoutModes[m.name]
	if len(aliases) < m.ports {
		return nil, fmt.Errorf("mode %s lists %d aliases for %d ports", m.name, len(aliases), m.ports)
	}
	base := ifNum(parent)
	per := assigned / m.ports
	var out []childPort
	for i := 0; i < m.ports; i++ {
		laneID := i * per
		f := map[string]string{
			"alias": aliases[i],
			"lanes": strings.Join(lanes[laneID:laneID+per], ","),
			"speed": strconv.Itoa(m.def),
			"index": idx[min(laneID, len(idx)-1)],
		}
		if m.ports == 1 {
			f["subport"] = "0"
		} else {
			f["subport"] = strconv.Itoa(i + 1)
		}
		if m.def/per >= 50000 {
			f["fec"] = "rs"
		}
		out = append(out, childPort{name: "Ethernet" + strconv.Itoa(base+laneID), fields: f})
	}
	return out, nil
}

// cageAlias is the faceplate label of a cage: the parent's alias, which a
// split cage's children carry with "/<n>" (Eth2/1 -> Eth2), so the port's
// name does not change on a split or a join.
func cageAlias(alias string, split bool) string {
	if !split {
		return alias
	}
	if i := strings.LastIndex(alias, "/"); i > 0 && atoi(alias[i+1:]) > 0 {
		return alias[:i]
	}
	return alias
}

// platformCage is the platform.json parent of cage idx.
func (s *swState) platformCage(idx int) (string, platformPort, bool) {
	for name, pp := range s.platform {
		if pp.cageIndex() == idx {
			return name, pp, true
		}
	}
	return "", platformPort{}, false
}

// cagePorts lists the PORT entries of cage idx, in lane order.
func (s *swState) cagePorts(idx int) []string {
	var out []string
	for name, f := range s.port {
		if atoi(f["index"]) == idx {
			out = append(out, name)
		}
	}
	sort.Slice(out, func(i, j int) bool { return ifNum(out[i]) < ifNum(out[j]) })
	return out
}

// applyBreakout is a breakout's effect on CONFIG_DB with -f: the cage's
// ports and every dependency on them (VLAN memberships, storm control, STP
// port settings, LAG memberships, their place in an ACL table) go -- not the
// L2MC rows, which no YANG leafref ties to a port on the image kit (sonic-
// buildimage 0010; the plan takes them out first, l2mcUnbind) -- the mode's children come, and
// BREAKOUT_CFG records the mode. The children carry no admin_status (down)
// and no MTU (SONiC's 9100): the driver writes the cage's intent on them.
func (s *swState) applyBreakout(parent string, pp platformPort, idx int, children []childPort, mode string) {
	// STATE_DB's supported_fecs was read for the old interfaces at the old
	// speed; the new ones' come with the next collect (shared map: copied).
	fecs := map[string]map[string]bool{}
	for name, f := range s.fecs {
		fecs[name] = f
	}
	for _, name := range s.cagePorts(idx) {
		delete(fecs, name)
	}
	// On a platform that lists them (the DX010; the virtual switch lists
	// none), the new interfaces' list is not known until then: the module's
	// FEC waits for it (plan.moduleFEC) rather than be written blind, where
	// portconfig would refuse a mode the new layout lacks and fail the batch.
	stale := map[string]bool{}
	for name := range s.fecsStale {
		stale[name] = true
	}
	for _, ch := range children {
		delete(fecs, ch.name)
		if len(s.fecs) > 0 {
			stale[ch.name] = true
		}
	}
	s.fecs, s.fecsStale = fecs, stale
	// supported_speeds likewise: the SAI answers per lane at the new mode.
	speeds := map[string][]int{}
	for name, sp := range s.laneSpeeds {
		speeds[name] = sp
	}
	for _, name := range s.cagePorts(idx) {
		delete(speeds, name)
	}
	for _, ch := range children {
		delete(speeds, ch.name)
	}
	s.laneSpeeds = speeds
	// The remembered per-interface writes the breakout ends, for the old
	// interfaces and the new ones alike: lane 1 keeps the old port's name,
	// so a copy kept under that name hides it from the rest of the plan
	// (docs/drivers/sonic.md 11.38).
	forget := s.cagePorts(idx)
	for _, ch := range children {
		forget = append(forget, ch.name)
	}
	s.pf.forget(forget)
	// -f takes the old ports out of every ACL table's ports@ (a YANG
	// leafref), the table stays; applyACL binds the children after the batch.
	gone := setOf(s.cagePorts(idx))
	for t, tb := range s.aclTables {
		keep := map[string]bool{}
		for p := range tb.ports {
			if !gone[p] {
				keep[p] = true
			}
		}
		if len(keep) != len(tb.ports) {
			tb.ports = keep
			s.aclTables[t] = tb
		}
	}
	for _, name := range s.cagePorts(idx) {
		delete(s.port, name)
		delete(s.members, name)
		delete(s.storm, name)
		delete(s.stp, name)
		for _, m := range s.lags {
			delete(m, name)
		}
	}
	for _, ch := range children {
		s.port[ch.name] = copyFields(ch.fields)
	}
	if s.brkout == nil {
		s.brkout = map[string]string{}
	}
	s.brkout[parent] = mode
}

// breakoutCommand is the write: -y answers the confirmation; -f removes
// the dependencies (the cage's VLAN memberships, which every port on this
// driver has) instead of refusing; no -l, because it loads
// /etc/sonic/port_breakout_config_db.json, which no SONiC build generates
// (absent on the VS) and whose absence fails the breakout. stdin is
// /dev/null: the breakout may still prompt ("Below Config can not be
// verified ... Do you wish to Continue?") for tables without a YANG model,
// and inside the `bash -s` batch that prompt would read the rest of the
// batch as its answer; with /dev/null it aborts and the batch stops there.
func breakoutCommand(parent, mode string) string {
	return fmt.Sprintf("config interface breakout -f -y %s %s </dev/null", parent, sshrun.ShellQuote(mode))
}

// breakoutSpeed handles a speed on a cage the platform can break out: a
// speed the current mode runs is a lane-speed change on every lane; any
// other is a new mode (the cage's intent is then written on the children by
// the rest of the plan), then the lane speed when the mode's default is not
// the one asked for (4x25G[10G] at 10G). want.ports, when set, also asks
// for a mode with that many ports (a module's native configuration,
// §10.9); write is pl.add, or pl.addOwn for the driver's own writes.
func (pl *plan) breakoutSpeed(p devicemodel.Port, d devicemodel.PortDesired, want laneCfg, parent string, pp platformPort, write func(int, string, func(*swState))) {
	cur, ok := parseMode(pl.sim.brkout[parent])
	if !ok {
		pl.note("port %d: BREAKOUT_CFG has no usable mode for %s (%q); speed not written", d.Index, parent, pl.sim.brkout[parent])
		return
	}
	fits := func(m brkMode) bool {
		return containsInt(m.speeds, want.speed) && (want.ports == 0 || m.ports == want.ports)
	}
	var target *brkMode
	if !fits(cur) {
		for _, m := range pp.modes() {
			if !fits(m) {
				continue
			}
			if target == nil || (m.def == want.speed && target.def != want.speed) {
				mm := m
				target = &mm
			}
		}
		switch {
		case target != nil:
		case pl.lanesRun(p.Index, want):
			// No mode lists the speed, but every lane of the current one
			// does in STATE_DB (1G on a DX010 lane in 4x25G, 2026-11-07):
			// what `config interface speed` checks (portconfig), and what
			// the cage claims while split. A lane speed, below.
		default:
			pl.note("port %d: %d Mb/s is not among the cage's breakout speeds %v; speed not written", d.Index, want.speed, pp.speeds())
			return
		}
	}
	if target == nil && pl.owned[p.Index] {
		// The mode runs the speed: on a cage a lane switch owns, the lane
		// speeds are the lane switch's, so the cage's speed only ever picks
		// the mode (split, re-split, join).
		return
	}
	if target != nil && pl.owned[p.Index] && target.ports > 1 && cur.ports > 1 {
		// Between split modes the lane switch decides, by its lanes'
		// speeds (laneLayout, docs/drivers/breakout.md 16.15); the cage's
		// speed here splits and joins. Followed, a forced 25G left on the
		// cage would undo the lane switch's 2x50G every cycle.
		pl.note("port %d: %d Mb/s on the cage asks for breakout mode %s; the cage is split (%s) and its lane switch sets the split mode by its lanes' speeds, so only a join is taken from the cage's speed; not written", d.Index, want.speed, target.name, cur.name)
		return
	}
	if target != nil {
		if pl.owned[p.Index] {
			// A lane switch's aggregates and mirrors go with its lanes; the
			// new lanes (or the joined cage) take the cage's intent.
			pl.dissolveLanes(d.Index, p.Index, write)
			delete(pl.owned, p.Index)
		}
		if !pl.breakoutTo(d, p.Index, want.speed, *target, parent, pp, write) {
			return
		}
		idx := p.Index
		port := pl.ports[d.Index]
		port.Interfaces = pl.sim.cagePorts(idx)
		port.IfName = port.Interfaces[0]
		pl.ports[d.Index] = port
	}
	// The lane speed, on every lane (a lane left at another speed would not
	// link with its neighbours' optic).
	for _, ln := range lanesOf(pl.ports[d.Index]) {
		lane := ln
		if isTrue(pl.sim.field(lane, "autoneg")) {
			write(d.Index, fmt.Sprintf("config interface autoneg %s disabled", lane), func(s *swState) { s.setField(lane, "autoneg", "off") })
		}
		if atoi(pl.sim.field(lane, "speed")) != want.speed {
			v := strconv.Itoa(want.speed)
			write(d.Index, fmt.Sprintf("config interface speed %s %s", lane, v), func(s *swState) { s.setField(lane, "speed", v) })
		}
	}
}

// breakoutTo writes the breakout of cage idx to mode target, with what has
// to leave CONFIG_DB and the chip around it (§11.8, §11.38, §11.40) --
// accounted to d.Index, for speed (notes only). False, with a note, when
// the cage cannot be broken out now; nothing is written then.
func (pl *plan) breakoutTo(d devicemodel.PortDesired, idx, speed int, target brkMode, parent string, pp platformPort, write func(int, string, func(*swState))) bool {
	if why := pl.breakoutBlocked(d, idx); why != "" {
		pl.note("port %d: %d Mb/s needs breakout mode %s, but the cage %s; take it out first; speed not written", d.Index, speed, target.name, why)
		return false
	}
	if len(pl.sim.mgmtNoGateway) > 0 {
		// The breakout validates the whole CONFIG_DB with sonic-yang,
		// which requires a gateway on every MGMT_INTERFACE row (§11.8).
		// A gateway is not the driver's to add: interfaces.j2 turns it
		// into a default route on eth0 in the management table, where
		// the syslog servers' forced rules would then send their traffic.
		pl.note("port %d: %d Mb/s needs breakout mode %s, and SONiC checks the whole config against its YANG model before a breakout; eth0's address %s (MGMT_INTERFACE) has no gateway, which the model requires, and the driver does not change eth0; speed not written (give the row a gateway or remove it: docs/drivers/sonic.md 11.8)", d.Index, speed, target.name, strings.Join(pl.sim.mgmtNoGateway, ", "))
		return false
	}
	if v := pl.sim.ntpGlobal["src_intf"]; strings.HasPrefix(v, "Vlan") {
		// The same check refuses a VLAN as NTP's source interface; the
		// NTP apply, which runs before the ports, clears it whenever
		// the controller's NTP servers are applied (§11.8).
		pl.note("port %d: %d Mb/s needs breakout mode %s, and SONiC's YANG check before a breakout refuses NTP|global src_intf %s (no VLAN is allowed there); it is cleared with the controller's NTP settings; speed not written", d.Index, speed, target.name, v)
		return false
	}
	children, err := pp.children(parent, target)
	if err != nil {
		pl.note("port %d: breakout %s of %s: %v; speed not written", d.Index, target.name, parent, err)
		return false
	}
	mode, par := target.name, parent
	if pl.sim.mgmtPortMissing {
		// `config interface breakout` validates the whole CONFIG_DB
		// with sonic-yang and fails on MGMT_INTERFACE|eth0's leafref to
		// a MGMT_PORT row that §10.6's hand fix never made (§11.8). The
		// row only names the port: interfaces.j2 and hostcfgd do not
		// read it, so nothing changes on eth0.
		pl.note("port %d: eth0 has an address (MGMT_INTERFACE) and no MGMT_PORT row, which the breakout's config validation needs; adding the row", d.Index)
		write(d.Index, "sonic-db-cli CONFIG_DB hset 'MGMT_PORT|eth0' alias eth0 admin_status up", func(s *swState) { s.mgmtPortMissing = false })
	}
	// The VLAN hold (CONFIG_DB STP_EXTERNAL|GLOBAL, l2.go, §11.45) is a
	// table with no YANG model, and the breakout stops for any such table
	// at a "Do you wish to Continue?" that /dev/null answers with an abort
	// (sonic-utilities config/main.py breakout_warnUser_extraTables, seen on
	// the VS): it leaves CONFIG_DB for the breakout and comes back after it.
	// Meanwhile an image with sonic-swss 0006 releases any VLAN it still
	// holds to the default instance (none once l2d has mapped them) and
	// makes the holding instance again on the way back.
	at := len(pl.ops)
	holdOut := pl.sim.l2.Hold != nil && pl.sim.l2.Hold.Running == "enabled"
	if holdOut {
		write(d.Index, holdOutCommand, nil)
	}
	// learn_mode is not in sonic-port.yang or sonic-portchannel.yang, so
	// port security's rows would fail the same whole-config check: they
	// leave CONFIG_DB for the breakout and come back after it. The ASIC
	// keeps dropping meanwhile (portmgrd passes only fields that remain).
	held := pl.learnModesHeld()
	for _, h := range held {
		write(d.Index, "sonic-db-cli CONFIG_DB hdel "+sshrun.ShellQuote(h.key)+" learn_mode", nil)
	}
	// The egress shapers' SCHEDULER rows fail the same check (pir
	// without cir, which Broadcom's SAI refuses on a port: §11.38), so
	// they leave CONFIG_DB too, every port's, and come back after it.
	shaped := pl.shapersHeld()
	for _, h := range shaped.ports {
		write(d.Index, "sonic-db-cli CONFIG_DB hdel "+sshrun.ShellQuote("PORT_QOS_MAP|"+h.lane)+" scheduler", nil)
	}
	for _, h := range shaped.scheds {
		write(d.Index, "sonic-db-cli CONFIG_DB del "+sshrun.ShellQuote("SCHEDULER|"+h.name), nil)
	}
	// Everything above belongs to every port, not to this cage. Where the
	// breakout is refused, or a wait before it runs out, set -e ends the batch
	// there: the shell's exit trap then puts the rows back, or the other ports
	// would lose their MAC filter and their limit at the next start.
	var back []string
	if holdOut {
		back = append(back, holdBackCommand)
	}
	for _, h := range held {
		back = append(back, "sonic-db-cli CONFIG_DB hset "+sshrun.ShellQuote(h.key)+" learn_mode "+h.mode)
	}
	for _, h := range shaped.scheds {
		back = append(back, schedulerSet(h.name, h.pir))
	}
	for _, h := range shaped.ports {
		back = append(back, "sonic-db-cli CONFIG_DB hset "+sshrun.ShellQuote("PORT_QOS_MAP|"+h.lane)+" scheduler "+h.sched)
	}
	if len(back) > 0 {
		pl.ops = slices.Insert(pl.ops, at, op{cmd: putBackTrap(back), idx: d.Index})
	}
	// An isolated port's bridge port cannot be removed (§11.38).
	pl.isolationLeave(d.Index, pl.sim.cagePorts(idx), write)
	// ... nor one that a static FDB entry names (§11.40).
	pl.fdbLeave(d.Index, pl.sim.cagePorts(idx), write)
	// ... nor may a spanning-tree state of a port that was up still be on
	// its way when the port leaves its VLANs (§11.51.3).
	pl.stpLeave(d.Index, pl.sim.cagePorts(idx), write)
	// The guard's counted rules name the lanes that go (acl_count.go).
	pl.dropInPortRules(d.Index, pl.sim.cagePorts(idx), write)
	// ... and so do the IGMP tables' rows (strings in YANG: -f leaves them).
	pl.l2mcUnbind(d.Index, pl.sim.cagePorts(idx), write)
	write(d.Index, breakoutCommand(parent, mode), func(s *swState) { s.applyBreakout(par, pp, idx, children, mode) })
	pl.layout[d.Index] = true
	if holdOut {
		write(d.Index, holdBackCommand, nil)
	}
	for _, h := range held {
		if h.lane != "" && pl.sim.port[h.lane] == nil {
			continue // a lane the breakout replaced; its children get theirs below
		}
		write(d.Index, "sonic-db-cli CONFIG_DB hset "+sshrun.ShellQuote(h.key)+" learn_mode "+h.mode, nil)
	}
	for _, h := range shaped.scheds {
		write(d.Index, schedulerSet(h.name, h.pir), nil)
	}
	for _, h := range shaped.ports {
		if pl.sim.pf.qos[h.lane] != h.sched {
			continue // a lane the breakout replaced; the egress plan writes its children's
		}
		write(d.Index, "sonic-db-cli CONFIG_DB hset "+sshrun.ShellQuote("PORT_QOS_MAP|"+h.lane)+" scheduler "+h.sched, nil)
	}
	if len(back) > 0 {
		pl.ops = append(pl.ops, op{cmd: putBackDone, idx: d.Index})
	}
	return true
}

// putBackTrap runs cmds when the batch's shell ends before putBackDone.
func putBackTrap(cmds []string) string {
	return "trap " + sshrun.ShellQuote("set +e; sudo "+strings.Join(cmds, " >/dev/null 2>&1; sudo ")+" >/dev/null 2>&1") + " EXIT"
}

const putBackDone = "trap - EXIT"

// lanesRun: the cage's current lanes all run speed by STATE_DB's
// supported_speeds (known only once the SAI has answered for them: not
// right after a breakout in the same plan), with the asked port count.
func (pl *plan) lanesRun(idx int, want laneCfg) bool {
	lanes := pl.sim.cagePorts(idx)
	if len(lanes) == 0 || (want.ports > 0 && want.ports != len(lanes)) {
		return false
	}
	for _, ln := range lanes {
		if !containsInt(pl.sim.laneSpeeds[ln], want.speed) {
			return false
		}
	}
	return true
}

// breakoutBlocked says why a cage cannot be broken out now: SONiC's -f
// would silently drop its aggregate membership or mirror session, which
// the controller still wants.
func (pl *plan) breakoutBlocked(d devicemodel.PortDesired, idx int) string {
	if d.LAG > 0 {
		return "is in an aggregate"
	}
	if d.MirrorSource > 0 {
		return "is a mirror destination"
	}
	for _, ln := range pl.sim.cagePorts(idx) {
		if pl.sim.lagOf(ln) != "" {
			return "is in an aggregate"
		}
		if pl.sim.mirrorTo(ln) != "" {
			return "is a mirror destination"
		}
		for _, m := range pl.sim.mirrors {
			for _, src := range strings.Split(m["src_port"], ",") {
				if strings.TrimSpace(src) == ln {
					return "is a mirror source"
				}
			}
		}
	}
	return ""
}
