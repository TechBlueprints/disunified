package sonic

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/TechBlueprints/disunified/internal/sshrun"
)

// Port isolation, port security, egress rate limits and LLDP-MED
// (docs/drivers/sonic.md §11.12). Each follows what Ubiquiti's own SONiC
// switch does where community SONiC 202511 has the same mechanism:
//
//   - Isolation is one SAI isolation group of type port, DUI_ISOLATION,
//     written to APPL_DB ISOLATION_GROUP_TABLE (orchagent's
//     isolationgrouporch; no CONFIG_DB table, no CLI): the isolated ports are
//     both its members and its bind ports, so traffic entering an isolated
//     port cannot leave through another isolated one.
//   - Port security is the ECS's learn mode: the port stops learning
//     (PORT|<p> or PORTCHANNEL|<pc> learn_mode drop: unknown source MACs are
//     dropped, not learnt, not forwarded), and each allowed MAC gets a static
//     FDB entry on the port in every VLAN the port carries (APPL_DB
//     FDB_TABLE, fdborch; the ECS learns them in software instead).
//   - The egress rate limit is a port shaper: a SCHEDULER profile
//     DUI_EGRESS_<kbps> (meter_type bytes, pir in bytes/s) named by
//     PORT_QOS_MAP|<p> scheduler (qosorch, SAI_PORT_ATTR_QOS_SCHEDULER_PROFILE_ID).
//   - LLDP-MED is lldpd's custom TLV for the TIA OUI's capabilities TLV
//     (00-12-BB subtype 1: capabilities "LLDP-MED capabilities", device
//     class 4 "network connectivity"), set per port with lldpcli, as the
//     ECS's lldp manager does.
//
// The APPL_DB rows and lldpd's settings do not survive a swss or lldp
// restart; the loop reconciles every cycle, so the next cycle restores
// them. learn_mode and the shaper are CONFIG_DB and kept by config save.
const (
	isoGroup      = "DUI_ISOLATION"
	isoKey        = "ISOLATION_GROUP_TABLE:" + isoGroup
	egressPrefix  = "DUI_EGRESS_"
	learnDrop     = "drop"
	learnHardware = "hardware"
)

// The LLDP-MED TLVs (TIA OUI 00-12-BB): subtype 1, capabilities -- "00,01"
// LLDP-MED capabilities, "00,03" with network policy too -- and device class
// 4 (network connectivity); subtype 2, the voice network policy: application
// 1 (voice), then tagged, the VLAN, L2 priority 5 and DSCP 0, the values the
// ECS's own lldp manager sends. lldpcli takes and reports them as comma-
// separated hex bytes.
const (
	medCaps      = "00,01,04"
	medCapsVoice = "00,03,04"
)

func medPolicy(vlan int) string {
	v := 1<<22 | (vlan&0xfff)<<9 | 5<<6
	return fmt.Sprintf("01,%02x,%02x,%02x", v>>16&0xff, v>>8&0xff, v&0xff)
}

func medSet(ln string, subtype int, info string) string {
	return fmt.Sprintf("docker exec lldp lldpcli configure ports %s lldp custom-tlv replace oui 00,12,bb subtype %d oui-info %s", ln, subtype, info)
}

func medUnset(ln string, subtype int) string {
	return fmt.Sprintf("docker exec lldp lldpcli unconfigure ports %s lldp custom-tlv oui 00,12,bb subtype %d", ln, subtype)
}

// normHex lower-cases and zero-pads lldpcli's comma-separated hex bytes so
// what the driver writes compares with what lldpcli reports.
func normHex(s string) string {
	parts := strings.Split(strings.ToLower(strings.TrimSpace(s)), ",")
	for i, p := range parts {
		if n, err := strconv.ParseUint(p, 16, 8); err == nil {
			parts[i] = fmt.Sprintf("%02x", n)
		}
	}
	return strings.Join(parts, ",")
}

// portFeat is the switch's side of the four features, read by collect.py.
type portFeat struct {
	// known: the collector printed the sections (captures before
	// 2026-11-07 lack them, and nothing is written then).
	known bool
	iso   map[string]bool   // DUI_ISOLATION's members ("" key absent = no group)
	fdb   map[string]string // APPL_DB FDB_TABLE static entries: "Vlan<id>:<mac>" -> port
	sched map[string]string // DUI_EGRESS_* scheduler -> its pir
	qos   map[string]string // PORT_QOS_MAP: interface -> scheduler
	// medKnown: the lldp_med section was read; med is each interface's
	// LLDP-MED capabilities TLV and medPol its network policy TLV, as
	// normalised hex ("" = not sent).
	medKnown bool
	med      map[string]string
	medPol   map[string]string
	// lldpKnown: the lldp_status section listed an interface (captures
	// before 2026-11-28 have none, and nothing is written then); lldpTx is
	// lldpd's administrative status of each interface it manages, as
	// collect.py prints it ("rx-and-tx", "rx-only", "tx-only", "disabled").
	lldpKnown bool
	lldpTx    map[string]string
	// dot1xAuth is each 802.1X-controlled interface's hosts disunified-l2d
	// admitted (STATE_DB DUI_DOT1X_TABLE): l2d writes their FDB entries,
	// and the plan keeps them (§11.26).
	dot1xAuth map[string][]string
}

func (f portFeat) clone() portFeat {
	c := portFeat{known: f.known, medKnown: f.medKnown, lldpKnown: f.lldpKnown, iso: map[string]bool{}, fdb: map[string]string{}, sched: map[string]string{}, qos: map[string]string{}, med: map[string]string{}, medPol: map[string]string{}, lldpTx: map[string]string{}, dot1xAuth: f.dot1xAuth}
	for k, v := range f.lldpTx {
		c.lldpTx[k] = v
	}
	for k := range f.iso {
		c.iso[k] = true
	}
	for k, v := range f.fdb {
		c.fdb[k] = v
	}
	for k, v := range f.sched {
		c.sched[k] = v
	}
	for k, v := range f.qos {
		c.qos[k] = v
	}
	for k, v := range f.med {
		c.med[k] = v
	}
	for k, v := range f.medPol {
		c.medPol[k] = v
	}
	return c
}

// readPortFeat fills portFeat from collect.py's appl_iso, appl_fdb,
// cfg_qos and lldp_med sections.
func readPortFeat(db map[string]table, sec map[string]string) portFeat {
	f := portFeat{iso: map[string]bool{}, fdb: map[string]string{}, sched: map[string]string{}, qos: map[string]string{}, med: map[string]string{}, medPol: map[string]string{}, lldpTx: map[string]string{}}
	for _, line := range strings.Split(sec["lldp_status"], "\n") {
		if fs := strings.Fields(line); len(fs) == 2 {
			f.lldpKnown = true
			f.lldpTx[fs[0]] = fs[1]
		}
	}
	_, a := sec["appl_iso"]
	_, b := sec["appl_fdb"]
	_, q := sec["cfg_qos"]
	f.known = a && b && q
	for k, v := range db["l2_dot1x"] {
		if n, ok := strings.CutPrefix(k, "DUI_DOT1X_TABLE|"); ok && v["authorized"] != "" {
			if f.dot1xAuth == nil {
				f.dot1xAuth = map[string][]string{}
			}
			f.dot1xAuth[n] = splitList(strings.ToLower(v["authorized"]))
		}
	}
	if g, ok := db["appl_iso"][isoKey]; ok {
		for _, p := range splitList(g["MEMBERS"]) {
			f.iso[p] = true
		}
	}
	for k, v := range db["appl_fdb"] {
		if v["type"] != "static" {
			continue
		}
		if key, ok := strings.CutPrefix(k, "FDB_TABLE:"); ok {
			f.fdb[strings.ToLower(key)] = v["port"]
		}
	}
	for k, v := range db["cfg_qos"] {
		if n, ok := strings.CutPrefix(k, "SCHEDULER|"); ok {
			f.sched[n] = v["pir"]
		} else if n, ok := strings.CutPrefix(k, "PORT_QOS_MAP|"); ok && v["scheduler"] != "" {
			f.qos[n] = v["scheduler"]
		}
	}
	// An empty section is lldpcli unread (the lldp container down): known
	// only once it lists a port.
	// Each line: "<port> <caps>|- [<policy>|-]" (before 2026-11-07's voice
	// VLAN, "<port> on|off": on was the plain capabilities TLV).
	for _, line := range strings.Split(sec["lldp_med"], "\n") {
		fs := strings.Fields(line)
		if len(fs) < 2 {
			continue
		}
		f.medKnown = true
		switch c := fs[1]; c {
		case "on":
			f.med[fs[0]] = medCaps
		case "off", "-":
		default:
			f.med[fs[0]] = normHex(c)
		}
		if len(fs) > 2 && fs[2] != "-" {
			f.medPol[fs[0]] = normHex(fs[2])
		}
	}
	return f
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// egressSched names the shaper profile for a rate; pir is bytes per second.
func egressSched(kbps int) string { return egressPrefix + strconv.Itoa(kbps) }
func egressPIR(kbps int) string   { return strconv.Itoa(kbps * 125) }

// egressPBS is the shaper's burst in bytes: 10 ms at the rate, at least
// two jumbo frames so a 9216-byte frame always fits.
func egressPBS(kbps int) string {
	return strconv.Itoa(max(kbps*125/100, 2*9216))
}

// schedulerSet writes an egress shaper profile from its pir (bytes/s).
// Never with a cir: sonic-scheduler.yang wants one beside a pir, but
// Broadcom's SAI refuses a minimum rate on a port scheduler and keeps it in
// the object, so every later set of that profile fails too (DX010,
// 2026-11-17, docs/drivers/sonic.md 11.38).
func schedulerSet(name, pir string) string {
	return fmt.Sprintf("sonic-db-cli CONFIG_DB hset %s meter_type bytes pir %s pbs %s", sshrun.ShellQuote("SCHEDULER|"+name), pir, egressPBS(atoi(pir)/125))
}

// forget drops what the plan remembers having written to interfaces a
// breakout deletes or makes (docs/drivers/sonic.md 11.38). lldpd forgets a
// deleted port's custom TLVs, and a port made again under the same name
// starts without them (2026-11-16); a PORT_QOS_MAP row is held out of
// CONFIG_DB for the breakout and given back only to the ports it leaves
// (shapersHeld). Kept: the isolation group, which lives in APPL_DB and
// orchagent's isolationgrouporch, which keeps a removed port's name as a
// pending member and adds the port of that name when it comes back (the
// plan rewrites the group whenever the set of names differs); the static
// FDB entries, keyed by name in APPL_DB, which no breakout touches.
func (f *portFeat) forget(names []string) {
	for _, n := range names {
		delete(f.med, n)
		delete(f.medPol, n)
		delete(f.qos, n)
		delete(f.lldpTx, n) // a new port starts at lldpd's default; written once read
	}
}

// isolationLeave takes ports out of the isolation group ahead of a
// breakout and waits for the chip to let them go: Broadcom's SAI refuses
// to remove the bridge port of an isolated port ("still in use by isolation
// group", SAI_STATUS_OBJECT_IN_USE), orchagent then keeps the port, and the
// breakout's CLI gives up after a minute with CONFIG_DB holding neither the
// old port nor the new ones (DX010, 2026-11-17, docs/drivers/sonic.md
// 11.38). The other isolated ports stay in the group throughout; the
// isolation plan after the breakout puts the new interfaces in. Written at
// once, not with the batch's other APPL_DB writes at its end.
func (pl *plan) isolationLeave(idx int, ports []string, write func(int, string, func(*swState))) {
	if !pl.sim.pf.known {
		return
	}
	var leave []string
	keep := map[string]bool{}
	for k := range pl.sim.pf.iso {
		keep[k] = true
	}
	for _, p := range ports {
		if keep[p] {
			leave = append(leave, p)
			delete(keep, p)
		}
	}
	if len(leave) == 0 {
		return
	}
	op := applOp{Op: "del", Table: "ISOLATION_GROUP_TABLE", Key: isoGroup}
	if len(keep) > 0 {
		list := strings.Join(sortedSet(keep), ",")
		op = applOp{Op: "set", Table: "ISOLATION_GROUP_TABLE", Key: isoGroup, FV: []string{"TYPE", "port", "PORTS", list, "MEMBERS", list}}
	}
	b, _ := json.Marshal([]applOp{op})
	write(idx, strings.TrimPrefix(applCommand, "sudo ")+" "+sshrun.ShellQuote(string(b)), func(s *swState) { s.pf.iso = keep })
	for _, p := range leave {
		write(idx, isolationWait(p), nil)
	}
}

// isolationWaitLimit bounds isolationWait: orchagent takes a port out of
// the group within a second when nothing is wrong.
const isolationWaitLimit = 10

// isolationWaitScript waits until the chip has no isolation group member
// for sys.argv[1] and the port is bound to no group (ASIC_DB, the port's
// oid from COUNTERS_DB), exiting 1 with the reason after sys.argv[2]
// seconds. Read-only; stdin is not read.
const isolationWaitScript = `import sys, time
from swsscommon.swsscommon import SonicV2Connector
port, limit = sys.argv[1], float(sys.argv[2])
db = SonicV2Connector(use_unix_socket_path=True)
db.connect(db.COUNTERS_DB)
db.connect(db.ASIC_DB)
oid = db.get(db.COUNTERS_DB, "COUNTERS_PORT_NAME_MAP", port)
if not oid:
    sys.exit(0)
end = time.time() + limit
while True:
    left = [k for k in (db.keys(db.ASIC_DB, "ASIC_STATE:SAI_OBJECT_TYPE_ISOLATION_GROUP_MEMBER:*") or [])
            if db.get(db.ASIC_DB, k, "SAI_ISOLATION_GROUP_MEMBER_ATTR_ISOLATION_OBJECT") == oid]
    bound = db.get(db.ASIC_DB, "ASIC_STATE:SAI_OBJECT_TYPE_PORT:" + oid, "SAI_PORT_ATTR_ISOLATION_GROUP") or "oid:0x0"
    if not left and bound == "oid:0x0":
        sys.exit(0)
    if time.time() > end:
        print("%s: orchagent has not taken the port out of the isolation group in %d s; not broken out (a bridge port in an isolation group cannot be removed, docs/drivers/sonic.md 11.38)" % (port, limit))
        sys.exit(1)
    time.sleep(0.2)
`

// isolationWait is the batch line that runs isolationWaitScript for port,
// in bridgePortWait's form.
func isolationWait(port string) string {
	lit, _ := json.Marshal(isolationWaitScript)
	return fmt.Sprintf("python3 -c %s %s %d </dev/null", sshrun.ShellQuote("exec("+string(lit)+")"), port, isolationWaitLimit)
}

// fdbLeave takes the static FDB entries that name ports out of APPL_DB
// ahead of a breakout and waits for the chip to drop them: each entry is a
// reference to the port's bridge port, which sairedis then refuses to
// remove ("reference count is 2, can't remove", SAI_STATUS_OBJECT_IN_USE),
// orchagent keeps the port, and the breakout's CLI gives up after a minute
// with CONFIG_DB holding neither the old port nor the new ones -- as for an
// isolated port (DX010, 2026-11-17, docs/drivers/sonic.md 11.40). The MAC
// filter's entries and 802.1X's admitted hosts alike; the port security
// plan after the breakout writes the new interfaces' entries. The port
// stays closed meanwhile: its learn mode is still drop in the chip, so an
// allowed host is refused for the seconds the breakout takes (fail closed).
// Written at once, not with the batch's other APPL_DB writes at its end.
func (pl *plan) fdbLeave(idx int, ports []string, write func(int, string, func(*swState))) {
	if !pl.sim.pf.known {
		return
	}
	on := map[string]bool{}
	for _, p := range ports {
		on[p] = true
	}
	var ops []applOp
	var keys []string
	waits := map[string]bool{}
	for _, k := range keysOf(pl.sim.pf.fdb) {
		if p := pl.sim.pf.fdb[k]; on[p] {
			ops = append(ops, applOp{Op: "del", Table: "FDB_TABLE", Key: fdbKey(k)})
			keys = append(keys, k)
			waits[p] = true
		}
	}
	if len(ops) == 0 {
		return
	}
	b, _ := json.Marshal(ops)
	write(idx, strings.TrimPrefix(applCommand, "sudo ")+" "+sshrun.ShellQuote(string(b)), func(s *swState) {
		for _, k := range keys {
			delete(s.pf.fdb, k)
		}
	})
	for _, p := range sortedSet(waits) {
		write(idx, fdbWait(p), nil)
	}
}

// fdbWaitLimit bounds fdbWait: fdborch removes a static entry within a
// second when nothing is wrong.
const fdbWaitLimit = 10

// fdbWaitScript waits until the chip has no static FDB entry on
// sys.argv[1]'s bridge port (ASIC_DB, the port's oid from COUNTERS_DB),
// exiting 1 with the reason after sys.argv[2] seconds. Read-only; stdin is
// not read.
const fdbWaitScript = `import sys, time
from swsscommon.swsscommon import SonicV2Connector
port, limit = sys.argv[1], float(sys.argv[2])
db = SonicV2Connector(use_unix_socket_path=True)
db.connect(db.COUNTERS_DB)
db.connect(db.ASIC_DB)
oid = db.get(db.COUNTERS_DB, "COUNTERS_PORT_NAME_MAP", port)
if not oid:
    sys.exit(0)
bps = set(k.split(":", 2)[2] for k in (db.keys(db.ASIC_DB, "ASIC_STATE:SAI_OBJECT_TYPE_BRIDGE_PORT:*") or [])
          if db.get(db.ASIC_DB, k, "SAI_BRIDGE_PORT_ATTR_PORT_ID") == oid)
end = time.time() + limit
while True:
    left = [k for k in (db.keys(db.ASIC_DB, "ASIC_STATE:SAI_OBJECT_TYPE_FDB_ENTRY:*") or [])
            if db.get(db.ASIC_DB, k, "SAI_FDB_ENTRY_ATTR_TYPE") == "SAI_FDB_ENTRY_TYPE_STATIC"
            and db.get(db.ASIC_DB, k, "SAI_FDB_ENTRY_ATTR_BRIDGE_PORT_ID") in bps]
    if not left:
        sys.exit(0)
    if time.time() > end:
        print("%s: %d static FDB entries still name the port's bridge port after %d s; not broken out (a bridge port that a static FDB entry names cannot be removed, docs/drivers/sonic.md 11.40)" % (port, len(left), limit))
        sys.exit(1)
    time.sleep(0.2)
`

// fdbWait is the batch line that runs fdbWaitScript for port, in
// isolationWait's form.
func fdbWait(port string) string {
	lit, _ := json.Marshal(fdbWaitScript)
	return fmt.Sprintf("python3 -c %s %s %d </dev/null", sshrun.ShellQuote("exec("+string(lit)+")"), port, fdbWaitLimit)
}

// heldShapers are the egress shapers a breakout takes out of CONFIG_DB and
// puts back: its YANG check refuses a SCHEDULER pir without a cir.
type heldShapers struct {
	ports  []struct{ lane, sched string }
	scheds []struct{ name, pir string }
}

func (pl *plan) shapersHeld() heldShapers {
	var h heldShapers
	for _, ln := range keysOf(pl.sim.pf.qos) {
		if s := pl.sim.pf.qos[ln]; strings.HasPrefix(s, egressPrefix) {
			h.ports = append(h.ports, struct{ lane, sched string }{ln, s})
		}
	}
	for _, n := range keysOf(pl.sim.pf.sched) {
		if strings.HasPrefix(n, egressPrefix) {
			h.scheds = append(h.scheds, struct{ name, pir string }{n, pl.sim.pf.sched[n]})
		}
	}
	return h
}

// learnTarget is where a port's learn mode lives: its PortChannel when it
// is a member (teammgrd hands PORTCHANNEL learn_mode to the LAG), else
// each lane.
func (pl *plan) secureTargets(d devicemodel.PortDesired) []string {
	if d.LAG > 0 {
		return []string{pcName(d.LAG)}
	}
	if pc := pl.sim.lagOf(lanesOf(pl.ports[d.Index])[0]); pc != "" {
		return []string{pc}
	}
	return lanesOf(pl.ports[d.Index])
}

// learnMode reads an interface's or PortChannel's CONFIG_DB learn_mode.
func (pl *plan) learnMode(iface string) string {
	if strings.HasPrefix(iface, "PortChannel") {
		return pl.sim.lagLearn[iface]
	}
	return pl.sim.field(iface, "learn_mode")
}

func (pl *plan) setLearnMode(idx int, iface, mode string) {
	tbl := "PORT|"
	if strings.HasPrefix(iface, "PortChannel") {
		tbl = "PORTCHANNEL|"
	}
	key := sshrun.ShellQuote(tbl + iface)
	set := func(s *swState, v string) {
		if strings.HasPrefix(iface, "PortChannel") {
			if v == "" {
				delete(s.lagLearn, iface)
			} else {
				s.lagLearn[iface] = v
			}
			return
		}
		s.setField(iface, "learn_mode", v)
	}
	if mode == "" {
		// Removing the field does not reach the ASIC (portmgrd passes only
		// the fields that remain), so the port goes back to hardware
		// learning first.
		pl.add(idx, "sonic-db-cli CONFIG_DB hset "+key+" learn_mode "+learnHardware, nil)
		pl.add(idx, "sonic-db-cli CONFIG_DB hdel "+key+" learn_mode", func(s *swState) { set(s, "") })
		return
	}
	pl.add(idx, "sonic-db-cli CONFIG_DB hset "+key+" learn_mode "+mode, func(s *swState) { set(s, mode) })
}

// portFeatures plans the four features for the pushed ports, after their
// VLANs and aggregates (the static FDB entries follow the VLANs).
func (pl *plan) portFeatures(ds []devicemodel.PortDesired, caps devicemodel.Capabilities) {
	if !pl.sim.pf.known {
		return
	}
	if caps.PortIsolation {
		pl.isolation(ds)
	}
	if caps.PortSecurity {
		pl.portSecurity(ds, caps.Dot1X)
	}
	if caps.EgressRateLimit {
		pl.egress(ds)
	}
	if caps.LLDPMED && pl.sim.pf.medKnown {
		pl.lldpMED(ds)
	}
	pl.applFlush()
}

// keptTargets are the interfaces of the switch's ports the push leaves out:
// one the loop withholds (its occupant is new) keeps what it has, which here
// means the isolation group and the static entries it is in -- both are
// written whole, from every port.
func (pl *plan) keptTargets(ds []devicemodel.PortDesired) map[string]bool {
	pushed := map[int]bool{}
	for _, d := range ds {
		pushed[d.Index] = true
	}
	kept := map[string]bool{}
	for idx, p := range pl.ports {
		if pushed[idx] || len(p.Interfaces) == 0 {
			continue
		}
		for _, t := range pl.secureTargets(devicemodel.PortDesired{Index: idx}) {
			kept[t] = true
		}
	}
	for _, d := range ds {
		for _, t := range pl.secureTargets(d) {
			delete(kept, t) // a PortChannel some other member of which is pushed
		}
	}
	return kept
}

func (pl *plan) isolation(ds []devicemodel.PortDesired) {
	want := map[string]bool{}
	first := 0
	for _, d := range ds {
		if !d.Isolation {
			continue
		}
		if first == 0 {
			first = d.Index
		}
		for _, t := range pl.secureTargets(d) {
			want[t] = true
		}
	}
	for t := range pl.keptTargets(ds) {
		if pl.sim.pf.iso[t] {
			want[t] = true
		}
	}
	if sameSet(want, pl.sim.pf.iso) {
		return
	}
	idx := first
	if idx == 0 {
		for _, d := range ds {
			for _, t := range pl.secureTargets(d) {
				if pl.sim.pf.iso[t] {
					idx = d.Index
				}
			}
		}
	}
	if len(want) == 0 {
		pl.applDel(idx, "ISOLATION_GROUP_TABLE", isoGroup, func(s *swState) { s.pf.iso = map[string]bool{} })
		return
	}
	list := strings.Join(sortedSet(want), ",")
	pl.applSet(idx, "ISOLATION_GROUP_TABLE", isoGroup, []string{"TYPE", "port", "PORTS", list, "MEMBERS", list}, func(s *swState) {
		s.pf.iso = map[string]bool{}
		for k := range want {
			s.pf.iso[k] = true
		}
	})
}

// dot1xClosed: 802.1X holds the port closed -- a mode that admits hosts
// one by one, or none -- and the port is no aggregate's member (802.1X
// authenticates one netdev: an aggregate's members stay open, l2.go).
func (pl *plan) dot1xClosed(d devicemodel.PortDesired) bool {
	return d.Dot1X.Closed() && d.LAG == 0 && pl.sim.lagOf(lanesOf(pl.ports[d.Index])[0]) == ""
}

// portSecurity plans the MAC filter's learn mode and static FDB entries,
// and 802.1X's closed ports (the same learn mode; their admitted hosts'
// entries are l2d's, kept here).
func (pl *plan) portSecurity(ds []devicemodel.PortDesired, dot1x bool) {
	wantFDB := map[string]string{}
	owner := map[string]int{}
	for _, d := range ds {
		closed := dot1x && pl.dot1xClosed(d)
		for _, t := range pl.secureTargets(d) {
			owner[t] = d.Index
			mode := ""
			if d.PortSecurity || closed {
				mode = learnDrop
			}
			if closed && pl.hold > 0 {
				// Held in the hold VLAN (§11.26.15): l2d writes an admitted
				// host's entries in the VLANs it moved the port into, which
				// CONFIG_DB does not show; every entry of an admitted host
				// on the port is l2d's.
				for k, port := range pl.sim.pf.fdb {
					if port != t {
						continue
					}
					if _, mac, ok := strings.Cut(k, ":"); ok && slices.Contains(pl.sim.pf.dot1xAuth[t], mac) {
						wantFDB[k] = t
					}
				}
			} else if closed {
				for _, mac := range pl.sim.pf.dot1xAuth[t] {
					for v := range pl.sim.members[t] {
						wantFDB[fmt.Sprintf("vlan%d:%s", v, mac)] = t
					}
				}
			}
			if have := pl.learnMode(t); have != mode && !(mode == "" && have == learnHardware) {
				pl.setLearnMode(d.Index, t, mode)
			}
			if !d.PortSecurity {
				continue
			}
			for _, mac := range d.AllowedMACs {
				for v := range pl.sim.members[t] {
					// A MAC is one bridge port's per VLAN: on a split cage
					// the first lane keeps it (11.40).
					k := fmt.Sprintf("vlan%d:%s", v, strings.ToLower(mac))
					if _, ok := wantFDB[k]; !ok {
						wantFDB[k] = t
					}
				}
			}
		}
	}
	kept := pl.keptTargets(ds)
	keys := make([]string, 0, len(pl.sim.pf.fdb))
	for k, port := range pl.sim.pf.fdb {
		if _, ok := wantFDB[k]; !ok && kept[port] {
			wantFDB[k] = port
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if wantFDB[k] == pl.sim.pf.fdb[k] {
			continue
		}
		key := k
		pl.applDel(owner[pl.sim.pf.fdb[k]], "FDB_TABLE", fdbKey(key), func(s *swState) { delete(s.pf.fdb, key) })
	}
	keys = keys[:0]
	for k := range wantFDB {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if pl.sim.pf.fdb[k] == wantFDB[k] {
			continue
		}
		key, port := k, wantFDB[k]
		pl.applSet(owner[port], "FDB_TABLE", fdbKey(key), []string{"port", port, "type", "static"}, func(s *swState) { s.pf.fdb[key] = port })
	}
}

// fdbKey turns the lower-case map key back into the FDB_TABLE key
// "Vlan<id>:<mac>".
func fdbKey(k string) string { return "V" + strings.TrimPrefix(k, "v") }

// APPL_DB rows reach orchagent only through ProducerStateTable (its
// consumers wait on the table's key set and channel; a plain HSET is never
// seen -- probed on the DX010, §11.12), so these writes are collected and
// run as one python3 call at the end of the batch: the script, base64 so
// the batch stays one line per command, then the marker and the operations
// as a JSON argument.
const applScript = `import json, sys
import swsscommon.swsscommon as sw
db = sw.DBConnector("APPL_DB", 0, True)
tables = {}
for op in json.loads(sys.argv[2]):
    t = tables.setdefault(op["table"], sw.ProducerStateTable(db, op["table"]))
    if op["op"] == "set":
        fv = op["fv"]
        t.set(op["key"], sw.FieldValuePairs([(fv[i], fv[i + 1]) for i in range(0, len(fv), 2)]))
    else:
        t._del(op["key"])
`

// applCommand runs applScript; its first argument names it in the process
// list and the journal.
var applCommand = "sudo python3 -c " + sshrun.ShellQuote("import base64; exec(base64.b64decode('"+base64.StdEncoding.EncodeToString([]byte(applScript))+"'))") + " disunified-appl"

// applLogged stands for applCommand in the apply log line.
const applLogged = "sudo python3 <ProducerStateTable> disunified-appl"

type applOp struct {
	Op    string   `json:"op"`
	Table string   `json:"table"`
	Key   string   `json:"key"`
	FV    []string `json:"fv,omitempty"`
}

func (pl *plan) applSet(idx int, table, key string, fv []string, effect func(*swState)) {
	pl.appl = append(pl.appl, applOp{Op: "set", Table: table, Key: key, FV: fv})
	pl.applEffect(idx, effect)
}

func (pl *plan) applDel(idx int, table, key string, effect func(*swState)) {
	pl.appl = append(pl.appl, applOp{Op: "del", Table: table, Key: key})
	pl.applEffect(idx, effect)
}

func (pl *plan) applEffect(idx int, effect func(*swState)) {
	if effect != nil {
		effect(pl.sim)
	}
	if idx > 0 {
		pl.changed[idx] = true
	}
}

// applFlush appends the collected APPL_DB writes to the batch as one call.
func (pl *plan) applFlush() {
	if len(pl.appl) == 0 {
		return
	}
	b, _ := json.Marshal(pl.appl)
	pl.ops = append(pl.ops, op{cmd: applCommand + " " + sshrun.ShellQuote(string(b))})
	pl.appl = nil
}

func (pl *plan) egress(ds []devicemodel.PortDesired) {
	used := map[string]bool{}
	for _, d := range ds {
		for _, ln := range lanesOf(pl.ports[d.Index]) {
			want := ""
			if d.EgressKbps > 0 {
				want = egressSched(d.EgressKbps)
				used[want] = true
				if pl.sim.pf.sched[want] != egressPIR(d.EgressKbps) {
					name, pir := want, egressPIR(d.EgressKbps)
					pl.add(d.Index, schedulerSet(name, pir), func(s *swState) { s.pf.sched[name] = pir })
				}
			}
			have := pl.sim.pf.qos[ln]
			if have == want || (want == "" && !strings.HasPrefix(have, egressPrefix)) {
				continue
			}
			lane, key := ln, sshrun.ShellQuote("PORT_QOS_MAP|"+ln)
			if want == "" {
				pl.add(d.Index, "sonic-db-cli CONFIG_DB hdel "+key+" scheduler", func(s *swState) { delete(s.pf.qos, lane) })
				continue
			}
			w := want
			pl.add(d.Index, "sonic-db-cli CONFIG_DB hset "+key+" scheduler "+w, func(s *swState) { s.pf.qos[lane] = w })
		}
	}
	// Profiles nothing names any more go after the ports moved off them.
	for _, ln := range keysOf(pl.sim.pf.qos) {
		used[pl.sim.pf.qos[ln]] = true
	}
	for _, name := range keysOf(pl.sim.pf.sched) {
		if used[name] {
			continue
		}
		n := name
		pl.add(0, "sonic-db-cli CONFIG_DB del "+sshrun.ShellQuote("SCHEDULER|"+n), func(s *swState) { delete(s.pf.sched, n) })
	}
}

func (pl *plan) lldpMED(ds []devicemodel.PortDesired) {
	for _, d := range ds {
		on := d.LLDPMED == nil || *d.LLDPMED
		wantCaps, wantPol := "", ""
		if on {
			wantCaps = medCaps
			if d.VoiceVLAN > 0 {
				wantCaps, wantPol = medCapsVoice, medPolicy(d.VoiceVLAN)
			}
		}
		for _, ln := range lanesOf(pl.ports[d.Index]) {
			lane := ln
			// The policy goes first when it goes, last when it comes: a
			// network policy is never sent without the capabilities that
			// announce it.
			if wantPol == "" && pl.sim.pf.medPol[lane] != "" {
				pl.add(d.Index, medUnset(lane, 2), func(s *swState) { delete(s.pf.medPol, lane) })
			}
			if pl.sim.pf.med[lane] != wantCaps {
				if wantCaps == "" {
					pl.add(d.Index, medUnset(lane, 1), func(s *swState) { delete(s.pf.med, lane) })
				} else {
					w := wantCaps
					pl.add(d.Index, medSet(lane, 1, w), func(s *swState) { s.pf.med[lane] = w })
				}
			}
			if wantPol != "" && pl.sim.pf.medPol[lane] != wantPol {
				w := wantPol
				pl.add(d.Index, medSet(lane, 2, w), func(s *swState) { s.pf.medPol[lane] = w })
			}
		}
	}
}

func sameSet(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k := range a {
		if !b[k] {
			return false
		}
	}
	return true
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// readBackPortFeat fills the ports' read-side settings from portFeat.
func readBackPortFeat(st *swState, p *devicemodel.Port, macsByIface map[string][]string) {
	if st == nil || !st.pf.known {
		return
	}
	ifs := lanesOf(*p)
	target := ifs[0]
	if pc := st.lagOf(target); pc != "" {
		target = pc
	}
	p.Isolated = st.pf.iso[target]
	learn := st.field(target, "learn_mode")
	if strings.HasPrefix(target, "PortChannel") {
		learn = st.lagLearn[target]
	}
	if learn == learnDrop {
		macs := macsByIface[target]
		dot1x := p.Dot1X.Closed() && !strings.HasPrefix(target, "PortChannel")
		if dot1x {
			// 802.1X closes the port with the same learn mode, and its
			// admitted hosts' static entries are l2d's: a MAC filter on
			// it shows only by entries of its own. Read as a MAC filter
			// with nothing allowed, the controller's UI showed the port
			// Disabled (its own rule for an empty list; live 2026-11-15,
			// docs/drivers/sonic.md §11.26.11).
			macs = withoutMACs(macs, st.pf.dot1xAuth[target])
		}
		if !dot1x || len(macs) > 0 {
			p.PortSecurity = true
			p.AllowedMACs = macs
		}
	}
	if n, ok := strings.CutPrefix(st.pf.qos[ifs[0]], egressPrefix); ok {
		p.EgressKbps = atoi(n)
	}
	if st.pf.medKnown {
		p.LLDPMEDOff = st.pf.med[ifs[0]] == ""
		if pol := st.pf.medPol[ifs[0]]; pol != "" {
			p.VoiceVLAN = policyVLAN(pol)
		}
	}
}

// withoutMACs is macs less those in drop (both lower case).
func withoutMACs(macs, drop []string) []string {
	var out []string
	for _, m := range macs {
		if !slices.Contains(drop, m) {
			out = append(out, m)
		}
	}
	return out
}

// staticMACs groups portFeat's static entries by port, each MAC once.
func staticMACs(f portFeat) map[string][]string {
	seen := map[string]map[string]bool{}
	for k, port := range f.fdb {
		_, mac, ok := strings.Cut(k, ":")
		if !ok {
			continue
		}
		if seen[port] == nil {
			seen[port] = map[string]bool{}
		}
		seen[port][mac] = true
	}
	out := map[string][]string{}
	for port, m := range seen {
		out[port] = keysOf(m)
	}
	return out
}

// heldLearn is a learn_mode row a breakout takes out of CONFIG_DB and puts
// back (breakout.go); lane is "" for a PortChannel's.
type heldLearn struct{ key, lane, mode string }

func (pl *plan) learnModesHeld() []heldLearn {
	var out []heldLearn
	for _, ln := range keysOf(pl.sim.port) {
		if m := pl.sim.port[ln]["learn_mode"]; m != "" {
			out = append(out, heldLearn{key: "PORT|" + ln, lane: ln, mode: m})
		}
	}
	for _, pc := range keysOf(pl.sim.lagLearn) {
		out = append(out, heldLearn{key: "PORTCHANNEL|" + pc, mode: pl.sim.lagLearn[pc]})
	}
	return out
}

// SwitchesLLDPMED implements devicemodel.LLDPMEDSwitcher.
func (c *Collector) SwitchesLLDPMED() bool { return true }

// policyVLAN reads the VLAN back out of a network policy TLV's bytes.
func policyVLAN(info string) int {
	b := strings.Split(info, ",")
	if len(b) != 4 {
		return 0
	}
	var v uint64
	for _, x := range b[1:] {
		n, err := strconv.ParseUint(x, 16, 8)
		if err != nil {
			return 0
		}
		v = v<<8 | n
	}
	return int(v>>9) & 0xfff
}
