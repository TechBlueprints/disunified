package sonic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/TechBlueprints/disunified/internal/atomicfile"
	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/TechBlueprints/disunified/internal/sshrun"
)

// The device controller (docs/drivers/sonic.md §6.3), the SSH key installer
// and the rebooter (§6.4).

// managedFile keeps, beside device.json, which NTP servers, syslog hosts and
// SNMP community the bridge itself put on the switch, so a later push
// removes only those and never the operator's own.
const managedFile = "sonic-managed.json"

type managedSet struct {
	NTP    []string `json:"ntp,omitempty"`
	Syslog []string `json:"syslog,omitempty"`
	SNMP   string   `json:"snmp,omitempty"`
	// Pinned is each NTP/syslog hostname's resolution, keyed "ntp|<host>"
	// or "syslog|<host>": a pool answers a different address on every
	// lookup, and re-resolving each push churned the switch's NTP list
	// forever (seen live). Kept while the hostname stays in the push and
	// its address stays configured on the switch.
	Pinned map[string]string `json:"pinned,omitempty"`
	// Dial is the address an address move adopted (the bridge dials it after
	// a restart even if the config file still names the old one);
	// PendingDial the address a move was switching to when it was cut short.
	Dial        string `json:"dial,omitempty"`
	PendingDial string `json:"pending_dial,omitempty"`
	// L3 is what the driver added for routed networks (l3.go), so that a
	// network leaving the push takes only what the driver made with it.
	L3 *l3Managed `json:"l3,omitempty"`
	// BGP is the controller's BGP file the driver loaded into FRR and the
	// objects it added (bgp.go).
	BGP *bgpManaged `json:"bgp,omitempty"`
}

func (c *Collector) loadManaged() error {
	if c.StateDir == "" {
		return nil
	}
	b, err := os.ReadFile(filepath.Join(c.StateDir, managedFile))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	var m managedSet
	if err := json.Unmarshal(b, &m); err != nil {
		// Not worth the switch: what the bridge owned is read again from the
		// pushes. The file is kept for the operator.
		p := filepath.Join(c.StateDir, managedFile)
		c.Log.Printf("sonic: WARNING: %s does not parse (%v): moved to %s.damaged and taken as empty; an address, route, DHCP server or BGP object the bridge added and UniFi no longer names stays until removed by hand", managedFile, err, managedFile)
		if err := os.Rename(p, p+".damaged"); err != nil {
			c.Log.Printf("sonic: moving %s aside: %v", managedFile, err)
		}
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range m.NTP {
		c.managedNTP[s] = true
	}
	for _, s := range m.Syslog {
		c.managedSyslog[s] = true
	}
	c.managedSNMP = m.SNMP
	for k, v := range m.Pinned {
		c.pinned[k] = v
	}
	c.savedDial, c.pendingDial = m.Dial, m.PendingDial
	if m.L3 != nil {
		c.managedL3 = m.L3.clone()
	}
	if m.BGP != nil {
		c.managedBGP = m.BGP.clone()
	}
	return nil
}

func (c *Collector) saveManaged() error {
	c.mu.Lock()
	m := c.managedLocked()
	dir := c.StateDir
	c.mu.Unlock()
	if dir == "" {
		return nil
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.Write(filepath.Join(dir, managedFile), append(b, '\n'), 0o600)
}

func sortedSet(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func copySet(m map[string]bool) map[string]bool {
	out := make(map[string]bool, len(m))
	for k := range m {
		out[k] = true
	}
	return out
}

// managedLocked is what the driver owns, as stored (c.mu held).
func (c *Collector) managedLocked() managedSet {
	m := managedSet{NTP: sortedSet(c.managedNTP), Syslog: sortedSet(c.managedSyslog), SNMP: c.managedSNMP, Dial: c.savedDial, PendingDial: c.pendingDial}
	if len(c.pinned) > 0 {
		m.Pinned = copyPins(c.pinned)
	}
	if !c.managedL3.empty() {
		l3 := c.managedL3.clone()
		m.L3 = &l3
	}
	if !c.managedBGP.empty() {
		b := c.managedBGP.clone()
		m.BGP = &b
	}
	return m
}

func copyPins(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// pinnedIP is the address an NTP/syslog server is configured by: itself
// for an IP; for a hostname, the address it resolved to when it first
// appeared in the push, kept while that address is still configured on
// the switch. Re-resolved only when the pinned address is gone from the
// switch (removed by hand, or absent at a bridge start) or when the
// hostname had left the push and came back (its pin was dropped then).
func (c *Collector) pinnedIP(kind, host string, pins map[string]string, configured func(string) bool) (string, error) {
	if ip := net.ParseIP(host); ip != nil {
		return ip.String(), nil
	}
	key := kind + "|" + host
	if ip, ok := pins[key]; ok && configured(ip) {
		return ip, nil
	}
	ip, err := c.resolve(host)
	if err != nil {
		delete(pins, key)
		return "", err
	}
	pins[key] = ip
	return ip, nil
}

// dropPins forgets the pins of hostnames no longer in the push.
func dropPins(kind string, hosts []string, pins map[string]string) {
	in := map[string]bool{}
	for _, h := range hosts {
		in[kind+"|"+h] = true
	}
	for k := range pins {
		if strings.HasPrefix(k, kind+"|") && !in[k] {
			delete(pins, k)
		}
	}
}

// resolve uses the Resolve hook (tests) or resolveIP.
func (c *Collector) resolve(host string) (string, error) {
	if c.Resolve != nil {
		return c.Resolve(host)
	}
	return resolveIP(host)
}

// resolveIP: SONiC takes addresses only, so a hostname is resolved by the
// bridge (IPv4 preferred).
func resolveIP(host string) (string, error) {
	if ip := net.ParseIP(host); ip != nil {
		return ip.String(), nil
	}
	ips, err := net.LookupHost(host)
	if err != nil || len(ips) == 0 {
		return "", fmt.Errorf("cannot resolve %q: %v", host, err)
	}
	for _, ip := range ips {
		if p := net.ParseIP(ip); p != nil && p.To4() != nil {
			return ip, nil
		}
	}
	return ips[0], nil
}

// deviceOp is one device-level write; logged is what the log shows (an SNMP
// community is a credential and is not logged).
type deviceOp struct {
	cmd, logged string
	effect      func(*swState)
}

// ApplyDevice implements devicemodel.DeviceController: the switch-wide
// settings, spanning tree through disunified-l2d (l2.go), DHCP guarding
// and the ACL rules (acl.go), then IGMP snooping (igmp.go).
func (c *Collector) ApplyDevice(ctx context.Context, d devicemodel.DeviceDesired) (int, error) {
	unlock, err := c.lockApply(ctx)
	if err != nil {
		return 0, fmt.Errorf("sonic device apply: %w", err)
	}
	defer unlock()
	// A step the switch refuses must not keep the ones after it from being
	// written: the DHCP guard, the client Block and the ACL rules come late,
	// and one refused NTP server would leave them off for good. Only a switch
	// that no longer answers ends the row.
	n := 0
	var errs []error
	step := func(f func(context.Context) (int, error)) bool {
		if len(errs) > 0 && (ctx.Err() != nil || lostSwitch(errs[len(errs)-1])) {
			return false
		}
		m, err := f(ctx)
		n += m
		if err != nil {
			errs = append(errs, err)
		}
		return err == nil
	}
	state := func() *swState {
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.state
	}
	step(c.saveAgain)
	step(func(ctx context.Context) (int, error) { return c.applyDevice(ctx, d) })
	// Not a UniFi setting: the default route the driver configures must
	// be in the kernel as well as in FRR (kroute.go).
	step(c.applyKernelRoute)
	if st := state(); st != nil && !st.stpFeature {
		c.l2SetSTP(d)
		c.l2SetDot1X(d, nasAddr(c.CurrentAddress()))
		if d.Dot1X != nil && d.Dot1X.Enabled && d.Dot1X.FallbackVLAN > 0 {
			// The Unauthorized VLAN (switch.dot1x.guest_vlan, 11.0.104): a
			// host not admitted would go there with its port open. Not
			// built: MAC authentication sees a host's first frame only on a
			// port that traps unknown sources, which an open port does not
			// (docs/drivers/sonic.md §11.26.16).
			c.warnOnce(fmt.Sprintf("dot1x guest %d", d.Dot1X.FallbackVLAN), "802.1X's Unauthorized VLAN (VLAN %d) is not applied: a host that is not admitted stays out of every VLAN (docs/drivers/sonic.md §11.26.16)", d.Dot1X.FallbackVLAN)
		}
		step(c.applyL2)
	}
	c.l3Set(d)
	if step(c.applyL3) {
		// Not a UniFi setting: the image's switch-wide DHCP trap, off unless
		// a VLAN relays (dhcp_relay.go). After the L3 batch, which turns it on
		// before a relay command and may have removed the last relay; not
		// after one that failed, whose relays are not known.
		step(c.applyDHCPRelayFeature)
	}
	c.bgpSet(d)
	step(c.applyBGP)
	c.ospfSet(d)
	step(c.applyOSPF)
	if st := state(); st != nil {
		c.aclSet(d, st)
		step(c.applyACL)
	}
	c.igmpSet(d)
	step(c.applyIGMP)
	return n, errors.Join(errs...)
}

// lostSwitch: the command did not fail on the switch; the switch did not
// answer, or went away under it.
func lostSwitch(err error) bool { return isDialError(err) || sshrun.SessionDropped(err) }

func (c *Collector) applyDevice(ctx context.Context, d devicemodel.DeviceDesired) (int, error) {
	c.mu.Lock()
	st, snap, dial := c.state, c.last, c.Dial
	mNTP, mSyslog, mSNMP := copySet(c.managedNTP), copySet(c.managedSyslog), c.managedSNMP
	pins := copyPins(c.pinned)
	before := c.managedLocked()
	c.mu.Unlock()
	if st == nil {
		return 0, fmt.Errorf("sonic apply switch: no snapshot yet")
	}
	sim := st.clone()
	var ops []deviceOp
	var notes []string
	add := func(cmd, logged string, eff func(*swState)) {
		if logged == "" {
			logged = cmd
		}
		ops = append(ops, deviceOp{cmd: "sudo " + cmd, logged: "sudo " + logged, effect: eff})
		if eff != nil {
			eff(sim)
		}
	}
	note := func(format string, args ...any) { notes = append(notes, fmt.Sprintf(format, args...)) }

	// STP: an image with the community daemon (FEATURE|stp) runs PVST
	// through `config spanning-tree`; without it disunified-l2d runs RSTP
	// (ApplyDevice, l2.go).
	if d.STPSet && sim.stpFeature {
		switch {
		case d.STPEnabled && d.STPMode == "mstp":
			note("MSTP requested; SONiC runs PVST (per-VLAN 802.1D) only; not written")
		default:
			enabled := sim.stpGlobal != nil
			if d.STPEnabled && !enabled {
				add("config spanning-tree enable pvst", "", func(s *swState) {
					s.stpGlobal = map[string]string{"mode": "pvst", "priority": "32768", "hello_time": "2", "forward_delay": "15", "max_age": "20"}
				})
			}
			if !d.STPEnabled && enabled {
				add("config spanning-tree disable pvst", "", func(s *swState) { s.stpGlobal = nil })
			}
			if d.STPEnabled && d.STPPriority > 0 && atoi(sim.stpGlobal["priority"]) != d.STPPriority {
				p := strconv.Itoa(d.STPPriority)
				add("config spanning-tree priority "+p, "", func(s *swState) { s.stpGlobal["priority"] = p })
			}
		}
	}
	// NTP and syslog: the controller's list is the switch's, as on UniFi's
	// own switches -- add what it names, remove every other server,
	// whoever configured it. The managed sets record what the controller
	// last set.
	if d.ManageNTP {
		ntpOps := len(ops)
		// chrony sends from NTP|global src_intf, the image's eth0 by
		// default: the in-band interface the bridge dials instead (§10.6).
		// sonic-ntp.yang leaves VLANs out of src_intf (commented out in
		// 202505, 202511 and 202611), and a VLAN there fails the sonic-yang check
		// every breakout runs (§11.8): for a VLAN the field goes, and
		// chrony.conf.j2 then binds nothing and the kernel sends from the
		// interface its route to the server uses -- the in-band one, on a
		// switch whose default route is in-band (§3 B3).
		if src := ntpSource(snap, sim, dial); src != "" && sim.ntpGlobal != nil {
			if _, set := sim.ntpGlobal["src_intf"]; strings.HasPrefix(src, "Vlan") && set {
				add("sonic-db-cli CONFIG_DB hdel "+sshrun.ShellQuote("NTP|global")+" src_intf", "", func(s *swState) { delete(s.ntpGlobal, "src_intf") })
			} else if !strings.HasPrefix(src, "Vlan") && sim.ntpGlobal["src_intf"] != src {
				add("sonic-db-cli CONFIG_DB hset "+sshrun.ShellQuote("NTP|global")+" src_intf "+src, "", func(s *swState) { s.ntpGlobal["src_intf"] = src })
			}
		}
		want, unresolved := map[string]bool{}, false
		for _, h := range d.NTPServers {
			ip, err := c.pinnedIP("ntp", h, pins, func(ip string) bool { return sim.ntp[ip] })
			if err != nil {
				unresolved = true
				note("NTP server %s; skipped, and the servers the switch has stay until it resolves", err)
				continue
			}
			want[ip] = true
			if !sim.ntp[ip] {
				a := ip
				add("config ntp add "+a, "", func(s *swState) { s.ntp[a] = true })
				mNTP[a] = true
			}
		}
		for _, ip := range sortedSet(sim.ntp) {
			// One DNS fault must not leave the switch without a time server.
			if want[ip] || unresolved {
				continue
			}
			a := ip
			add("config ntp del "+a, "", func(s *swState) { delete(s.ntp, a) })
		}
		if !unresolved {
			mNTP = want
		}
		dropPins("ntp", d.NTPServers, pins)
		if len(ops) == ntpOps {
			c.chronyNudge(ctx, snap, st, dial) // an NTP write restarts chrony anyway
		}
	}
	if d.ManageSyslog {
		want, unresolved := map[string]bool{}, false
		var hosts []string
		for _, h := range d.SyslogHosts {
			host, port := h, "514"
			if hh, pp, err := net.SplitHostPort(h); err == nil {
				host, port = hh, pp
			}
			// The port goes into a root command line.
			if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
				note("syslog host %s: port %q is not a port number; skipped", host, port)
				continue
			}
			hosts = append(hosts, host)
			ip, err := c.pinnedIP("syslog", host, pins, func(ip string) bool { _, ok := sim.syslog[ip]; return ok })
			if err != nil {
				unresolved = true
				note("syslog host %s; skipped, and the hosts the switch has stay until it resolves", err)
				continue
			}
			want[ip] = true
			cur, ok := sim.syslog[ip]
			if cur == "" {
				cur = "514"
			}
			if ok && cur == port {
				continue
			}
			a, p := ip, port
			if ok {
				add("config syslog del "+a, "", func(s *swState) { delete(s.syslog, a) })
			}
			add("config syslog add "+a+" --port "+p, "", func(s *swState) { s.syslog[a] = p })
			mSyslog[a] = true
		}
		on := map[string]bool{}
		for ip := range sim.syslog {
			on[ip] = true
		}
		for _, ip := range sortedSet(on) {
			if want[ip] || unresolved {
				continue
			}
			a := ip
			add("config syslog del "+a, "", func(s *swState) { delete(s.syslog, a) })
		}
		if !unresolved {
			mSyslog = want
		}
		dropPins("syslog", hosts, pins)
	}

	// SNMP: UniFi's one read-only community is the switch's only one --
	// the image's own (`public`) and any other go, and the site's SNMP off
	// (no community) leaves none. /etc/sonic/snmp.yml goes first: every
	// `config snmp community` call restarts the snmp container, whose
	// start imports the file's communities into CONFIG_DB again (§10.1).
	var ymlDrop []string
	if d.SNMPSet {
		want := d.SNMPCommunity
		if !sim.snmpYmlOK {
			note("SNMP: /etc/sonic/snmp.yml could not be read on the switch; a community it names comes back at every snmp restart")
		}
		for _, n := range sortedSet(sim.snmpYml) {
			if n != want {
				ymlDrop = append(ymlDrop, n)
				delete(sim.snmpYml, n)
			}
		}
		if want != "" && !sim.snmp[want] {
			w := want
			add("config snmp community add "+sshrun.ShellQuote(w)+" RO", "config snmp community add <community> RO", func(s *swState) { s.snmp[w] = true })
		}
		for _, old := range sortedSet(sim.snmp) {
			if old == want {
				continue
			}
			o := old
			add("config snmp community del "+sshrun.ShellQuote(o), "config snmp community del <community>", func(s *swState) { delete(s.snmp, o) })
		}
		mSNMP = want
	}

	// Time zone: the pushed POSIX rule mapped onto a zone the switch lists
	// (zones.go); `config clock timezone` takes zone names only.
	if tz := strings.TrimSpace(d.Timezone); tz != "" {
		cur := sim.meta["timezone"]
		if cur == "" {
			cur = "UTC" // SONiC's default when DEVICE_METADATA has none
		}
		if tz != cur {
			zs, err := c.zoneTable(ctx)
			target, ok, why := "", false, ""
			if err == nil {
				target, ok, why = zoneFor(tz, cur, zs)
			} else {
				why = err.Error()
			}
			switch {
			case !ok:
				note("time zone %q: %s; not written", tz, why)
			case !zoneNameRe.MatchString(target):
				note("time zone %q maps to %q, which is not a plain zone name; not written", tz, target)
			case target != cur:
				z := target
				add("config clock timezone "+z, "", func(s *swState) { s.meta["timezone"] = z })
			}
		}
	}
	// Hostname (control.hostname): the controller's resolv.host.1.name.
	if h := strings.TrimSpace(d.Hostname); h != "" {
		if why := badHostname(h); why != "" {
			note("hostname %q from the controller %s; not written", h, why)
		} else if h != sim.meta["hostname"] {
			name := h
			add("config hostname "+name, "", func(s *swState) { s.meta["hostname"] = name })
		}
		// rsyslog-config.sh renders `hostname` into rsyslog.conf as text
		// and only runs at boot or on a syslog-server change, so after a
		// rename syslog keeps the old name. Once hostcfgd has set the
		// Linux hostname (it runs after `config hostname` returns, so not
		// in the batch that renamed), restart rsyslog-config: it renders
		// again and restarts rsyslog when the file changed.
		if want := sim.meta["hostname"]; want != "" && sim.kernelHost == want && rsyslogStale(sim.rsyslogHosts, want) {
			add("systemctl restart rsyslog-config", "", func(s *swState) { s.rsyslogHosts = []string{want} })
		}
	}

	for _, n := range notes {
		c.warnOnce("device: "+n, "%s", n)
	}
	commitManaged := func() {
		c.mu.Lock()
		c.managedNTP, c.managedSyslog, c.managedSNMP, c.pinned = mNTP, mSyslog, mSNMP, pins
		after := c.managedLocked()
		c.mu.Unlock()
		if reflect.DeepEqual(before, after) {
			return
		}
		if err := c.saveManaged(); err != nil {
			c.Log.Printf("sonic: keeping %s: %v (the bridge's NTP/syslog/SNMP ownership is held in memory)", managedFile, err)
		}
	}
	changed := 0
	if len(ymlDrop) > 0 {
		c.Log.Printf("sonic apply switch: %s <community> x%d (/etc/sonic/snmp.yml, before the snmp restarts)", snmpYmlCommand, len(ymlDrop))
		if _, err := c.run(ctx, snmpYmlCommand, snmpYmlScript(ymlDrop)); err != nil {
			return 0, fmt.Errorf("sonic apply switch settings: snmp.yml: %w", redact(err, ymlDrop...))
		}
		changed++
		c.mu.Lock()
		if c.state == st {
			next := st.clone()
			for _, n := range ymlDrop {
				delete(next.snmpYml, n)
			}
			c.state = next
		}
		c.mu.Unlock()
	}
	if len(ops) == 0 {
		commitManaged()
		return changed, nil
	}
	cmds := make([]string, 0, len(ops)+1)
	logged := make([]string, 0, len(ops)+1)
	for _, o := range ops {
		cmds = append(cmds, o.cmd)
		logged = append(logged, o.logged)
	}
	cmds = append(cmds, "sudo config save -y")
	logged = append(logged, "sudo config save -y")
	c.Log.Printf("sonic apply switch: %s", strings.Join(logged, " ; "))
	if err := c.runBatch(ctx, cmds); err != nil {
		return 0, fmt.Errorf("sonic apply switch settings: %w", redact(err, append(sortedSet(st.snmp), d.SNMPCommunity, mSNMP)...))
	}
	c.mu.Lock()
	c.state = sim
	c.mu.Unlock()
	commitManaged()
	return changed + len(ops), nil
}

// snmpYmlCommand rewrites /etc/sonic/snmp.yml without the communities the
// script on stdin names (snmpYmlScript).
const snmpYmlCommand = "bash -s -- disunified-snmp-yml"

// snmpYmlScript drops the named communities from /etc/sonic/snmp.yml: from
// the four keys snmp_yml_to_configdb.py reads, a scalar key goes, a list
// keeps the rest, an emptied list goes. Every other key stays (the
// importer exits 1 without snmp_location). The file is written only if
// something changed, through a temporary file in /etc/sonic moved into
// place. The names travel on stdin, never on a command line.
func snmpYmlScript(drop []string) string {
	names, _ := json.Marshal(drop) // a JSON list of strings is a Python list literal
	var b strings.Builder
	b.WriteString("set -e\n")
	b.WriteString("f=/etc/sonic/snmp.yml\n")
	b.WriteString(`[ -f "$f" ] || exit 0` + "\n")
	b.WriteString(`sudo python3 - "$f" <<'DISUNIFIED_SNMP_YML'` + "\n")
	b.WriteString(`import os, sys, tempfile, yaml
path = sys.argv[1]
drop = set(` + string(names) + `)
with open(path) as f:
    y = yaml.safe_load(f) or {}
changed = False
for k in ("snmp_rocommunity", "snmp_rocommunities", "snmp_rwcommunity", "snmp_rwcommunities"):
    if k not in y:
        continue
    v = y[k]
    if isinstance(v, list):
        keep = [c for c in v if str(c) not in drop]
        if len(keep) != len(v):
            changed = True
            if keep:
                y[k] = keep
            else:
                del y[k]
    elif v is not None and str(v) in drop:
        del y[k]
        changed = True
if changed:
    fd, tmp = tempfile.mkstemp(dir=os.path.dirname(path), prefix=".snmp.yml.")
    with os.fdopen(fd, "w") as f:
        yaml.safe_dump(y, f, default_flow_style=False, sort_keys=False)
    os.chmod(tmp, 0o644)
    os.replace(tmp, path)
`)
	b.WriteString("DISUNIFIED_SNMP_YML\n")
	return b.String()
}

// chronyNudge repairs what chrony's boot hook leaves (§10.6): it runs
// `chronyc onoffline` two seconds after chronyd starts, before the in-band
// route exists, so every source is marked offline -- and nothing runs it
// again (SONiC's if-up hook fires for ifupdown interfaces only). When
// servers are configured, the interface chrony sends from has carrier and
// `chronyc activity` counts no source online and some offline (`sources`
// shows an offline source as `?` with reach 0, the same as an unreachable
// one), `sudo chronyc onoffline` (it only sets online a source that has a
// route now) runs once per collect, logged once per episode; not a
// setting, so not counted.
func (c *Collector) chronyNudge(ctx context.Context, snap *devicemodel.Snapshot, st *swState, dial string) {
	if !st.chronyKnown || len(st.ntp) == 0 || snap == nil {
		return
	}
	stuck := st.chronyOnline == 0 && st.chronyOffline > 0
	c.mu.Lock()
	episode, done := c.chronyStuck, c.chronyNudged == snap
	if !stuck {
		c.chronyStuck = false
	}
	c.mu.Unlock()
	if !stuck {
		if episode {
			c.Log.Printf("sonic: chrony: NTP sources online again (%d)", st.chronyOnline)
		}
		return
	}
	src := ntpSource(snap, st, dial)
	if src == "" || !st.carrier[src] || done {
		return
	}
	c.mu.Lock()
	c.chronyNudged, c.chronyStuck = snap, true
	c.mu.Unlock()
	if !episode {
		var names []string
		for _, s := range st.chrony {
			names = append(names, s.Name)
		}
		c.Log.Printf("sonic: chrony: every NTP source offline (%d: %s) while %s is up -- chrony's boot hook marks sources offline before the in-band route exists, and nothing marks them online again; running `sudo chronyc onoffline` once a cycle until they are online", st.chronyOffline, strings.Join(names, ", "), src)
	}
	if _, err := c.run(ctx, "sudo chronyc onoffline", ""); err != nil {
		c.warnOnce("chronyc onoffline: "+err.Error(), "sonic: chrony: `sudo chronyc onoffline`: %v", err)
	}
}

// ntpSource is the interface chrony should send from (§10.6): the one
// carrying the address the bridge dials, when CONFIG_DB holds that address
// in an in-band table (VLAN_INTERFACE, INTERFACE, PORTCHANNEL_INTERFACE,
// LOOPBACK_INTERFACE) -- chrony.conf.j2 binds only to an interface whose
// address its table holds. "" when the bridge dials eth0 (its default is
// then right) or the address is not known.
func ntpSource(snap *devicemodel.Snapshot, st *swState, dial string) string {
	if snap == nil {
		return ""
	}
	isDialled := map[string]bool{}
	for _, ip := range dialAddrs(dial) {
		isDialled[ip] = true
	}
	for _, a := range snap.System.Addresses {
		if isDialled[a.IP] && st.ifaddrs[fmt.Sprintf("%s|%s/%d", a.Iface, a.IP, a.PrefixLen)] {
			return a.Iface
		}
	}
	return ""
}

// rsyslogHosts reads collect.py's rsyslog_tmpl section: the hostname each
// `$template SONiC...` line was rendered with, the first word of the
// template string with no rsyslog property in it ("%...%"). nil when the
// section holds no template (absent, unreadable, or an older collect.py).
func rsyslogHosts(body string) []string {
	var out []string
	for _, line := range strings.Split(body, "\n") {
		if !strings.HasPrefix(line, "$template SONiC") {
			continue
		}
		_, tmpl, ok := strings.Cut(line, ",")
		if !ok {
			continue
		}
		for _, w := range strings.Fields(tmpl) {
			if !strings.Contains(w, "%") && !strings.Contains(w, `"`) && !strings.Contains(w, `\`) {
				out = append(out, w)
				break
			}
		}
	}
	return out
}

// rsyslogStale: some SONiC template still carries another name than want.
func rsyslogStale(hosts []string, want string) bool {
	for _, h := range hosts {
		if h != want {
			return true
		}
	}
	return false
}

// badHostname says why a name cannot be the switch's hostname, "" if it
// can: RFC 1123 labels (letters, digits, inner hyphens, 1-63 each), and at
// most 63 characters in all -- SONiC's YANG (stypes:hostname) caps the
// whole name there.
func badHostname(h string) string {
	if len(h) > 63 {
		return "is longer than SONiC's 63 characters"
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 {
			return "has an empty or over-long label"
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return "has a label that starts or ends with a hyphen"
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return "is not a DNS name (RFC 1123: letters, digits, hyphens)"
			}
		}
	}
	return ""
}

func equalSets(a, b map[string]bool) bool {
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

// redact keeps SNMP communities out of an error that echoes a command.
func redact(err error, secrets ...string) error {
	s := err.Error()
	secrets = slices.Clone(secrets)
	sort.Slice(secrets, func(i, j int) bool { return len(secrets[i]) > len(secrets[j]) }) // one may hold another
	for _, x := range secrets {
		if x != "" {
			s = strings.ReplaceAll(s, x, "<community>")
		}
	}
	return redacted{s, err}
}

// redacted is an error whose text carries no secret; what it wraps still
// tells a lost switch from a refused command (lostSwitch).
type redacted struct {
	text string
	err  error
}

func (r redacted) Error() string { return r.text }
func (r redacted) Unwrap() error { return r.err }

// --- SSH keys ---

const (
	keysBegin = "# disunified-managed-begin"
	keysEnd   = "# disunified-managed-end"
	// keysCommand rewrites the login user's authorized_keys: the script on
	// stdin keeps every line outside the bridge's block and replaces the
	// block, through a temporary file moved into place.
	keysCommand = "bash -s -- disunified-authorized-keys"
)

var (
	keyTypeRe  = regexp.MustCompile(`^[a-z0-9@.-]+$`)
	keyValueRe = regexp.MustCompile(`^[A-Za-z0-9+/]+=*$`)
)

// InstallSSHKeys implements devicemodel.SSHKeyInstaller: every key the
// controller pushes, in the bridge's marked block of the login user's
// ~/.ssh/authorized_keys. Lines outside the block -- the operator's own key,
// the bridge's own -- are never touched. Compared by "<type> <value>".
func (c *Collector) InstallSSHKeys(ctx context.Context, keys []devicemodel.SSHKey) (int, error) {
	c.mu.Lock()
	st := c.state
	c.mu.Unlock()
	if st == nil {
		return 0, fmt.Errorf("sonic install ssh keys: no snapshot yet")
	}
	var lines []string
	want := map[string]bool{}
	for _, k := range keys {
		typ, val := strings.TrimSpace(k.Type), strings.TrimSpace(k.Value)
		if !keyTypeRe.MatchString(typ) || !keyValueRe.MatchString(val) {
			c.warnOnce("key "+typ+" "+val, "a pushed SSH key is not a public key line (%q); skipped", typ)
			continue
		}
		id := typ + " " + val
		if want[id] {
			continue
		}
		want[id] = true
		line := id
		if cm := sanitizeComment(k.Comment); cm != "" {
			line += " " + cm
		}
		lines = append(lines, line)
	}
	have := map[string]bool{}
	for _, l := range st.keys {
		if f := strings.Fields(l); len(f) >= 2 {
			have[f[0]+" "+f[1]] = true
		}
	}
	if equalSets(have, want) {
		return 0, nil
	}
	if _, err := c.run(ctx, keysCommand, keysScript(lines)); err != nil {
		return 0, fmt.Errorf("sonic install ssh keys: %w", err)
	}
	c.mu.Lock()
	if c.state == st {
		next := st.clone()
		next.keys = append([]string(nil), lines...)
		c.state = next
	}
	c.mu.Unlock()
	return len(lines), nil
}

// sanitizeComment keeps a key comment to printable characters on one line.
func sanitizeComment(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= 0x20 && r != 0x7f {
			b.WriteRune(r)
		}
	}
	return strings.TrimSpace(b.String())
}

// keysScript rewrites ~/.ssh/authorized_keys with the block replaced (or
// removed, for no keys), atomically.
func keysScript(lines []string) string {
	var b strings.Builder
	b.WriteString("set -e\n")
	b.WriteString(`f="$HOME/.ssh/authorized_keys"` + "\n")
	b.WriteString(`mkdir -p "$HOME/.ssh" && chmod 700 "$HOME/.ssh" && touch "$f"` + "\n")
	b.WriteString(`tmp=$(mktemp "$HOME/.ssh/.authorized_keys.XXXXXX")` + "\n")
	b.WriteString(`awk '$0=="` + keysBegin + `"{skip=1;next} $0=="` + keysEnd + `"{skip=0;next} !skip' "$f" > "$tmp"` + "\n")
	if len(lines) > 0 {
		b.WriteString(`cat >> "$tmp" <<'DISUNIFIED_KEYS'` + "\n")
		b.WriteString(keysBegin + "\n")
		for _, l := range lines {
			b.WriteString(l + "\n")
		}
		b.WriteString(keysEnd + "\n")
		b.WriteString("DISUNIFIED_KEYS\n")
	}
	b.WriteString(`chmod 600 "$tmp" && mv -f "$tmp" "$f"` + "\n")
	return b.String()
}

// Reboot implements devicemodel.Rebooter (only with control.reboot). SONiC's
// reboot script can take the SSH session down before `sudo reboot` returns
// (live on the DX010, 2026-11-01: the switch went down 9 s after the
// request and the call ran into the apply deadline): a session that drops
// once the command was sent (sshrun.SessionDropped) is the reload under
// way, not a failure. The connection goes with the switch, so it is closed
// and the next collect dials the rebooted switch afresh.
func (c *Collector) Reboot(ctx context.Context) error {
	// Wait for a write under way (a lane switch's batch runs from its own
	// loop) rather than cut it between its commands and its config save.
	unlock, err := c.lockApply(ctx)
	if err != nil {
		return fmt.Errorf("sonic reboot: %w", err)
	}
	defer unlock()
	c.Log.Printf("sonic: rebooting the switch at the controller's request")
	_, err = c.run(ctx, "sudo reboot", "")
	if sshrun.SessionDropped(err) {
		c.Log.Printf("sonic: the connection dropped while `sudo reboot` ran (%v): the switch is going down", err)
		err = nil
	}
	if err == nil {
		_ = c.runner().Close()
	}
	return err
}
