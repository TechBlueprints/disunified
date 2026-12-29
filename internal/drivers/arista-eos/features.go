package aristaeos

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// Shapes and translations for the feature keys the controller sends once
// the device claims capabilities: FEC, storm control, BPDU guard, STP mode
// and priority, IGMP snooping. Read-back comes from `show storm-control`,
// `show ip igmp snooping`, and the running config as JSON (verified on
// 4.26.14M; `show running-config | json` over SSH can carry raw control
// characters, eAPI serialises it cleanly).

type showStormControl struct {
	Interfaces map[string]struct {
		TrafficTypes map[string]struct {
			Level         int    `json:"level"` // hundredths of a percent when thresholdType == percentage
			ThresholdType string `json:"thresholdType"`
			// Drop is the frames this type's storm control dropped on the
			// interface: one count per interface and type, the CLI's Drops
			// column (4.26.14M, docs/fixtures/arista-eos-4.26.14M/
			// storm-control-all-types/). Arista's MIB defines the same count
			// as a Counter64 (ARISTA-STORM-CONTROL-MIB aristaStormControlIfDrops).
			Drop uint64 `json:"drop"`
		} `json:"trafficTypes"`
	} `json:"interfaces"`
}

type showIGMPSnooping struct {
	State string `json:"igmpSnoopingState"`
	VLANs map[string]struct {
		State string `json:"igmpSnoopingState"`
	} `json:"vlans"`
}

// showRunningConfig is EOS's structured config: top-level command -> its
// sub-commands (a section) or null (a one-liner).
type showRunningConfig struct {
	Cmds map[string]*configSection `json:"cmds"`
}

type configSection struct {
	Cmds map[string]*configSection `json:"cmds"`
}

var (
	stormRe = regexp.MustCompile(`^storm-control (broadcast|multicast|unknown-unicast) level ([0-9.]+)$`)
	prioRe  = regexp.MustCompile(`^spanning-tree priority (\d+)$`)
	modeRe  = regexp.MustCompile(`^spanning-tree mode (\S+)$`)
)

// applyRunningConfig fills per-port configured state and switch-level STP
// from the running config.
type mirrorSession struct{ src, dst int }

var (
	mirrorSrcRe = regexp.MustCompile(`^monitor session (\d+) source (Ethernet[\d/]+)`)
	mirrorDstRe = regexp.MustCompile(`^monitor session (\d+) destination (Ethernet[\d/]+)`)
)

// sessions picks the monitor sessions that belong to this set of ports:
// the device's own (named by a port index) for the fold, a lane switch's
// (laneSession) for the lanes. It returns the session of each destination
// port, by index.
func applyRunningConfig(ports []devicemodel.Port, sys *devicemodel.System, rc showRunningConfig, key ifKey, sessions func(int) bool) (mirrors map[int]int) {
	byIndex := map[int]*devicemodel.Port{}
	for i := range ports {
		byIndex[ports[i].Index] = &ports[i]
	}
	mirrorSessions := map[int]mirrorSession{}
	mirrors = map[int]int{}
	defer func() {
		for n, ms := range mirrorSessions {
			if p := byIndex[ms.dst]; p != nil && ms.src > 0 {
				p.MirrorFrom = ms.src
				mirrors[ms.dst] = n
			}
		}
	}()
	for section, body := range rc.Cmds {
		if strings.HasPrefix(section, "interface Ethernet") {
			slot, lane, ok := key(strings.TrimPrefix(section, "interface "))
			if !ok || lane > 1 || body == nil {
				continue
			}
			p := byIndex[slot]
			if p == nil {
				continue
			}
			portfast, bpdufilter := false, false
			fecRS, fecFC := false, false
			for line := range body.Cmds {
				switch {
				case line == "spanning-tree portfast":
					portfast = true
				case line == "spanning-tree bpdufilter enable":
					bpdufilter = true
				case line == "spanning-tree bpduguard enable":
					p.BPDUGuard = true
				case line == "error-correction encoding reed-solomon":
					fecRS = true
				case line == "error-correction encoding fire-code":
					fecFC = true
				case line == "no error-correction encoding":
					p.FECConfig = devicemodel.FECDisabled
				}
			}
			// The encodings are additive (fec.go); with both configured the
			// interface runs Reed-Solomon (fec-auto/, the fc-rs capture).
			switch {
			case fecRS:
				p.FECConfig = devicemodel.FECRS
			case fecFC:
				p.FECConfig = devicemodel.FECFC
			}
			p.STPEdge = portfast && bpdufilter
			continue
		}
		if section == "ip dhcp snooping" {
			sys.DHCPSnooping = true
		}
		if strings.HasPrefix(section, "snmp-server community ") {
			sys.SNMPCommunities = append(sys.SNMPCommunities, strings.Fields(strings.TrimPrefix(section, "snmp-server community "))[0])
		}
		if strings.HasPrefix(section, "ntp server ") {
			sys.NTPServers = append(sys.NTPServers, strings.Fields(strings.TrimPrefix(section, "ntp server "))[0])
		}
		if strings.HasPrefix(section, "logging host ") {
			f := strings.Fields(strings.TrimPrefix(section, "logging host "))
			if len(f) >= 2 && f[1] != "514" {
				sys.SyslogHosts = append(sys.SyslogHosts, net.JoinHostPort(f[0], f[1]))
			} else if len(f) >= 1 {
				sys.SyslogHosts = append(sys.SyslogHosts, f[0])
			}
		}
		if m := prioRe.FindStringSubmatch(section); m != nil {
			sys.STPPriority, _ = strconv.Atoi(m[1])
		}
		// monitor session <n> source EthernetX [both] / destination EthernetY
		if m := mirrorSrcRe.FindStringSubmatch(section); m != nil {
			n, _ := strconv.Atoi(m[1])
			if !sessions(n) {
				continue
			}
			slot, _, _ := key(m[2])
			mirrorSessions[n] = mirrorSession{src: slot, dst: mirrorSessions[n].dst}
		}
		if m := mirrorDstRe.FindStringSubmatch(section); m != nil {
			n, _ := strconv.Atoi(m[1])
			if !sessions(n) {
				continue
			}
			slot, _, _ := key(m[2])
			mirrorSessions[n] = mirrorSession{src: mirrorSessions[n].src, dst: slot}
		}
		if m := modeRe.FindStringSubmatch(section); m != nil && m[1] == "none" {
			sys.STPMode = "none"
		}
	}
	return mirrors
}

func applyStormControl(ports []devicemodel.Port, sc showStormControl, key ifKey) {
	byIndex := map[int]*devicemodel.Port{}
	for i := range ports {
		byIndex[ports[i].Index] = &ports[i]
	}
	for name, e := range sc.Interfaces {
		slot, _, ok := key(name)
		if !ok {
			continue
		}
		p := byIndex[slot]
		if p == nil || len(e.TrafficTypes) == 0 {
			continue
		}
		spec := &devicemodel.StormControlSpec{}
		for typ, t := range e.TrafficTypes {
			// The drops count whatever the threshold's unit: a lane of a
			// split cage adds its own (the port is the cage).
			h := &p.Health
			switch typ {
			case "broadcast":
				h.StormDropsBroadcast += t.Drop
			case "multicast":
				h.StormDropsMulticast += t.Drop
			case "unknown-unicast":
				h.StormDropsUnicast += t.Drop
			}
			if t.ThresholdType != "percentage" {
				continue
			}
			pct := float64(t.Level) / 100
			switch typ {
			case "broadcast":
				spec.BroadcastPct = &pct
			case "multicast":
				spec.MulticastPct = &pct
			case "unknown-unicast":
				spec.UnknownUnicastPct = &pct
			}
		}
		p.StormCtrl = spec
	}
}

func igmpSnooping(v showIGMPSnooping) map[int]bool {
	out := map[int]bool{}
	for k, e := range v.VLANs {
		if id, err := strconv.Atoi(k); err == nil {
			out[id] = e.State == "enabled" && v.State == "enabled"
		}
	}
	return out
}

// ---- apply side ----

func fecCommands(p devicemodel.Port, d devicemodel.PortDesired) []string {
	if d.FEC == nil || *d.FEC == p.FECConfig {
		return nil
	}
	switch *d.FEC {
	case devicemodel.FECRS:
		return []string{"error-correction encoding reed-solomon"}
	case devicemodel.FECFC:
		return []string{"error-correction encoding fire-code"}
	case devicemodel.FECDisabled:
		if p.FECConfig == "" {
			return nil // EOS default (auto-negotiated), nothing configured to remove
		}
		return []string{"no error-correction encoding"}
	}
	return nil
}

func pctEqual(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func stormCommands(p devicemodel.Port, d devicemodel.PortDesired) []string {
	have, want := p.StormCtrl, d.StormCtrl
	if have == nil {
		have = &devicemodel.StormControlSpec{}
	}
	if want == nil {
		want = &devicemodel.StormControlSpec{}
	}
	var cmds []string
	for _, t := range []struct {
		kw   string
		have *float64
		want *float64
	}{
		{"broadcast", have.BroadcastPct, want.BroadcastPct},
		{"multicast", have.MulticastPct, want.MulticastPct},
		{"unknown-unicast", have.UnknownUnicastPct, want.UnknownUnicastPct},
	} {
		if pctEqual(t.have, t.want) {
			continue
		}
		if t.want == nil {
			cmds = append(cmds, "no storm-control "+t.kw)
		} else {
			cmds = append(cmds, fmt.Sprintf("storm-control %s level %s", t.kw, strconv.FormatFloat(*t.want, 'f', -1, 64)))
		}
	}
	return cmds
}

// stpEdgeCommands maps UniFi's per-port "STP disabled" onto an edge port
// that neither sends nor honours BPDUs: `spanning-tree portfast` +
// `spanning-tree bpdufilter enable` (verified on 4.26).
func stpEdgeCommands(p devicemodel.Port, d devicemodel.PortDesired) []string {
	switch {
	case d.STPEdge && !p.STPEdge:
		return []string{"spanning-tree portfast", "spanning-tree bpdufilter enable"}
	case !d.STPEdge && p.STPEdge:
		return []string{"no spanning-tree portfast", "no spanning-tree bpdufilter"}
	}
	return nil
}

func bpduGuardCommands(p devicemodel.Port, d devicemodel.PortDesired) []string {
	switch {
	case d.BPDUGuard && !p.BPDUGuard:
		return []string{"spanning-tree bpduguard enable"}
	case !d.BPDUGuard && p.BPDUGuard:
		return []string{"no spanning-tree bpduguard"}
	}
	return nil
}

// ApplyDevice implements devicemodel.DeviceController: STP mode/priority and
// per-VLAN IGMP snooping, diffed against the last snapshot.
func (c *Collector) ApplyDevice(ctx context.Context, d devicemodel.DeviceDesired) (int, error) {
	unlock, err := c.lockApply(ctx)
	if err != nil {
		return 0, fmt.Errorf("eos apply switch: %w", err)
	}
	defer unlock()
	c.mu.Lock()
	snap := c.last
	c.mu.Unlock()
	if snap == nil {
		return 0, fmt.Errorf("eos apply switch: no snapshot yet")
	}
	var cmds []string
	if d.STPSet {
		mode := "none"
		if d.STPEnabled {
			switch d.STPMode {
			case "mstp":
				mode = "mstp"
			case "stp", "rstp", "":
				mode = "rstp" // EOS runs RSTP for both; classic STP is not offered
			default:
				mode = d.STPMode
			}
		}
		if mode != snap.System.STPMode {
			cmds = append(cmds, "spanning-tree mode "+mode)
		}
		if d.STPEnabled && d.STPPriority > 0 && d.STPPriority != snap.System.STPPriority {
			cmds = append(cmds, "spanning-tree priority "+strconv.Itoa(d.STPPriority))
		}
	}
	vlanIDs := make([]int, 0, len(d.IGMPSnooping))
	for id := range d.IGMPSnooping {
		vlanIDs = append(vlanIDs, id)
	}
	sort.Ints(vlanIDs)
	for _, id := range vlanIDs {
		want := d.IGMPSnooping[id]
		have, known := snap.System.IGMPSnooping[id]
		if known && have == want {
			continue
		}
		if want {
			cmds = append(cmds, "ip igmp snooping vlan "+strconv.Itoa(id))
		} else {
			cmds = append(cmds, "no ip igmp snooping vlan "+strconv.Itoa(id))
		}
	}
	// d.DHCPSnooping never reaches EOS's own `ip dhcp snooping`, which is
	// Option-82 insertion with no trusted-port model (`ip dhcp snooping
	// trust` is invalid) and blocks nothing (verified live 2026-09-20). It
	// and d.DHCPGuards become the guard block of the driver's per-port ACLs
	// instead (applyACL, below).
	if d.SNMPSet {
		// UniFi's one read-only community is the switch's only one: every
		// other is removed, and the site's SNMP off (no community) leaves
		// none. `no snmp-server community NAME` and `snmp-server community
		// NAME ro` both checked on 4.26.14M in an aborted config session
		// (2026-10-31).
		for _, cmty := range snap.System.SNMPCommunities {
			if cmty != d.SNMPCommunity {
				cmds = append(cmds, "no snmp-server community "+cmty)
			}
		}
		if d.SNMPCommunity != "" && !containsString(snap.System.SNMPCommunities, d.SNMPCommunity) {
			cmds = append(cmds, "snmp-server community "+d.SNMPCommunity+" ro")
		}
	}
	if d.ManageNTP {
		cmds = append(cmds, listDiff("ntp server ", snap.System.NTPServers, d.NTPServers)...)
	}
	if d.ManageSyslog {
		cmds = append(cmds, listDiff("logging host ", snap.System.SyslogHosts, d.SyslogHosts)...)
	}
	// The client Block: static MAC drop entries in every VLAN (block.go).
	blockCmds, blockWant := c.blockCommandsFor(d, snap)
	cmds = append(cmds, blockCmds...)
	n := 0
	serr := error(nil)
	if len(cmds) > 0 {
		// A setting EOS refuses must not keep the guard and the rules below
		// from being written.
		if serr = c.applySwitchSettings(ctx, snap, d, cmds); serr == nil {
			n = len(cmds)
		}
		if serr == nil && len(blockCmds) > 0 {
			c.mu.Lock()
			c.macDrops = blockWant
			c.mu.Unlock()
		}
	}
	// The DHCP guard and the ACL rules go last, in a session of their own
	// that the switch reverts unless the bridge still reaches it.
	want, werr := aclWantFrom(d, snap.VLANs, c.dhcpGuard)
	werr = errors.Join(werr, c.holdIfCutsManagement(d, &want))
	m, aerr := c.applyACL(ctx, snap, want)
	return n + m, errors.Join(serr, werr, aerr)
}

// applySwitchSettings writes ApplyDevice's switch-wide batch and records it
// in the snapshot, so the next apply is a no-op until a poll says otherwise.
func (c *Collector) applySwitchSettings(ctx context.Context, snap *devicemodel.Snapshot, d devicemodel.DeviceDesired, cmds []string) error {
	batch := append([]string{"enable", "configure"}, cmds...)
	batch = append(batch, "end", "write memory")
	if err := c.configure(ctx, batch); err != nil {
		return fmt.Errorf("eos apply switch settings: %w", err)
	}
	c.mu.Lock()
	if c.last == snap {
		updated := *snap
		if d.STPSet {
			if d.STPEnabled {
				updated.System.STPMode = "rstp"
				if d.STPPriority > 0 {
					updated.System.STPPriority = d.STPPriority
				}
			} else {
				updated.System.STPMode = "none"
			}
		}
		updated.System.IGMPSnooping = map[int]bool{}
		for k, v := range snap.System.IGMPSnooping {
			updated.System.IGMPSnooping[k] = v
		}
		for k, v := range d.IGMPSnooping {
			updated.System.IGMPSnooping[k] = v
		}
		if d.SNMPSet {
			c.managedSNMP = d.SNMPCommunity
			updated.System.SNMPCommunities = nil
			if d.SNMPCommunity != "" {
				updated.System.SNMPCommunities = []string{d.SNMPCommunity}
			}
		}
		if d.ManageNTP {
			updated.System.NTPServers = append([]string(nil), d.NTPServers...)
		}
		if d.ManageSyslog {
			updated.System.SyslogHosts = append([]string(nil), d.SyslogHosts...)
		}
		c.last = &updated
	}
	c.mu.Unlock()
	return nil
}

// listDiff turns a have/want list of "<prefix><value>" config lines into
// the add/remove commands. Syslog hosts are "host[:port]" and become
// `logging host <host> [port]`.
func listDiff(prefix string, have, want []string) []string {
	norm := func(v string) string {
		if prefix == "logging host " {
			if h, port, err := net.SplitHostPort(v); err == nil {
				return h + " " + port
			}
		}
		return v
	}
	haveSet := map[string]bool{}
	for _, v := range have {
		haveSet[norm(v)] = true
	}
	wantSet := map[string]bool{}
	for _, v := range want {
		wantSet[norm(v)] = true
	}
	var cmds []string
	for _, v := range want {
		if !haveSet[norm(v)] {
			cmds = append(cmds, prefix+norm(v))
		}
	}
	for _, v := range have {
		if !wantSet[norm(v)] {
			cmds = append(cmds, "no "+prefix+strings.TrimSuffix(norm(v), " ro"))
		}
	}
	return cmds
}

// CyclePort implements devicemodel.PortCycler: shutdown every lane, wait,
// no shutdown. The controller's "port-cycle" command.
func (c *Collector) CyclePort(ctx context.Context, idx int) error {
	unlock, err := c.lockApply(ctx)
	if err != nil {
		return fmt.Errorf("eos port-cycle: %w", err)
	}
	defer unlock()
	c.mu.Lock()
	snap := c.last
	c.mu.Unlock()
	if snap == nil {
		return fmt.Errorf("eos port-cycle: no snapshot yet")
	}
	var lanes []string
	for _, p := range snap.Ports {
		if p.Index == idx {
			lanes = p.Interfaces
			if len(lanes) == 0 {
				lanes = []string{p.IfName}
			}
		}
	}
	if len(lanes) == 0 {
		return fmt.Errorf("eos port-cycle: no port %d", idx)
	}
	down := []string{"enable", "configure"}
	up := []string{"enable", "configure"}
	for _, l := range lanes {
		down = append(down, "interface "+l, "shutdown")
		up = append(up, "interface "+l, "no shutdown")
	}
	if err := c.configure(ctx, append(down, "end")); err != nil {
		return fmt.Errorf("eos port-cycle down: %w", err)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(3 * time.Second):
	}
	if err := c.configure(ctx, append(up, "end")); err != nil {
		return fmt.Errorf("eos port-cycle up: %w", err)
	}
	return nil
}

// Reboot implements devicemodel.Rebooter: save and reload. EOS asks for
// confirmation on `reload`; `reload now` skips it.
func (c *Collector) Reboot(ctx context.Context) error {
	return c.configure(ctx, []string{"enable", "write memory", "reload now"})
}

// InstallSSHKeys implements devicemodel.SSHKeyInstaller for the bridge's own
// user (the one the transport authenticates as, or SSHKeyUser when set).
//
// EOS 4.26.14M keeps one key per user. `ssh-key secondary <key>` is accepted,
// but "secondary" is taken for a part of the key's text: it replaces the key
// before it and leaves a line in authorized_keys that sshd cannot use (seen on
// the switch, 2026-12-28). So one of the controller's keys is installed: the
// one that is there already, or the first. A key the controller no longer
// lists goes, by being replaced or, with no key left, removed.
func (c *Collector) InstallSSHKeys(ctx context.Context, keys []devicemodel.SSHKey) (int, error) {
	unlock, err := c.lockApply(ctx)
	if err != nil {
		return 0, fmt.Errorf("eos ssh keys: %w", err)
	}
	defer unlock()
	user := c.sshKeyUser
	if user == "" {
		return 0, fmt.Errorf("eos ssh keys: no target user configured")
	}
	c.mu.Lock()
	snap, have, ours := c.last, c.installedKey, c.controllerKey
	c.mu.Unlock()
	if snap == nil {
		return 0, fmt.Errorf("eos ssh keys: no snapshot yet")
	}
	record := func(key string) {
		c.mu.Lock()
		c.installedKey, c.controllerKey = key, keyValue(key)
		c.mu.Unlock()
	}
	want := ""
	for _, k := range keys {
		line := strings.TrimSpace(k.Type + " " + k.Value + " " + strings.ReplaceAll(k.Comment, " ", "_"))
		if want == "" || keyValue(line) == keyValue(have) {
			want = line
		}
	}
	if len(keys) > 1 {
		c.noteOnce(fmt.Sprintf("eos ssh keys: EOS keeps one key per user: %d of the controller's %d keys are not on the switch", len(keys)-1, len(keys)))
	}
	cmds := []string{"enable", "configure"}
	n := 0
	switch {
	case want != "" && keyValue(want) == keyValue(have):
		record(have)
		return 0, nil
	case want != "":
		cmds, n = append(cmds, "username "+user+" ssh-key "+want), 1
	case ours == "" || ours != keyValue(have):
		return 0, nil // no key, or one that was never the controller's
	case c.keyIsLogin:
		c.noteOnce("eos ssh keys: the controller lists no key any more; the one on the switch stays, because it is what this bridge may log in with")
		return 0, nil
	default:
		c.logf("eos ssh keys: the controller lists no key any more: removing %s's", user)
		cmds = append(cmds, "no username "+user+" ssh-key")
	}
	if err := c.configure(ctx, append(cmds, "end", "write memory")); err != nil {
		return 0, fmt.Errorf("eos ssh keys: %w", err)
	}
	record(want)
	return n, nil
}

// keyValue is a key line's "<type> <value>": EOS may store or echo the comment
// differently, and a key present on the switch must not be rewritten every
// start.
func keyValue(line string) string {
	f := strings.Fields(line)
	if len(f) < 2 {
		return ""
	}
	return f[0] + " " + f[1]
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

// sshKeyFromRunningConfig is the user's key line as "<type> <value>
// <comment>", "" for none. A "secondary" line is none: sshd cannot use it
// (InstallSSHKeys), and writing a key replaces it.
func sshKeyFromRunningConfig(rc showRunningConfig, user string) string {
	for section := range rc.Cmds {
		if key, ok := strings.CutPrefix(section, "username "+user+" ssh-key "); ok && !strings.HasPrefix(key, "secondary ") {
			return key
		}
	}
	return ""
}

// showErrdisabled is `show interfaces status errdisabled`.
type showErrdisabled struct {
	InterfaceStatuses map[string]struct {
		CauseReasons []string `json:"causes"`
		Reason       string   `json:"reason"`
	} `json:"interfaceStatuses"`
}

func applyErrdisabled(ports []devicemodel.Port, ed showErrdisabled, key ifKey) {
	byIndex := map[int]*devicemodel.Port{}
	for i := range ports {
		byIndex[ports[i].Index] = &ports[i]
	}
	for name, e := range ed.InterfaceStatuses {
		slot, _, ok := key(name)
		if !ok {
			continue
		}
		p := byIndex[slot]
		if p == nil {
			continue
		}
		reason := e.Reason
		if reason == "" && len(e.CauseReasons) > 0 {
			reason = strings.Join(e.CauseReasons, ",")
		}
		if reason == "" {
			reason = "errdisabled"
		}
		if p.Fault == "" {
			p.Fault = "errdisabled: " + reason
		}
	}
}

// lagCommands: join or leave a channel group. Every lane of a cage joins
// the same group (LACP active). The Port-Channel interface gets the VLAN
// config in vlanTarget. lag is the scope's aggregate id (0 = none), base
// the scope's first channel group (0 for the device's own ports, a lane
// switch's laneBase), so the group is Port-Channel<base+lag>.
func lagCommands(p devicemodel.Port, lag, base int) []string {
	switch {
	case lag > 0 && p.LAGID != lag:
		return []string{"channel-group " + strconv.Itoa(base+lag) + " mode active"}
	case lag == 0 && p.LAGID > 0:
		return []string{"no channel-group"}
	}
	return nil
}

// mirrorCommands are switch-level: session number = base + destination
// port index (the lane in a lane scope). A cage with a lane switch (child)
// is neither source nor destination of the device's own sessions.
//
// have is each destination's session in the running config: one made by hand
// has a number of its own, and removing base + index would then be refused, or
// take another session down.
func mirrorCommands(ports []devicemodel.Port, desired []devicemodel.PortDesired, base int, have map[int]int, child map[int]bool, note func(string, ...any)) []string {
	byIndex := map[int]devicemodel.Port{}
	for _, p := range ports {
		byIndex[p.Index] = p
	}
	var cmds []string
	for _, d := range desired {
		p, ok := byIndex[d.Index]
		if !ok {
			continue
		}
		if d.MirrorSource > 0 && (child[d.Index] || child[d.MirrorSource]) {
			if p.MirrorFrom != d.MirrorSource {
				note("port %d: a mirror from port %d involves a lane switch's cage; its lanes mirror on the lane switch; not written", d.Index, d.MirrorSource)
			}
			continue
		}
		n := strconv.Itoa(base + d.Index)
		old := n
		if s, ok := have[d.Index]; ok {
			old = strconv.Itoa(s)
		}
		switch {
		case d.MirrorSource > 0 && p.MirrorFrom != d.MirrorSource:
			src, ok := byIndex[d.MirrorSource]
			if !ok {
				continue
			}
			if p.MirrorFrom > 0 {
				cmds = append(cmds, "no monitor session "+old) // EOS refuses to remove a session that does not exist
			}
			for _, lane := range laneNames(src) {
				cmds = append(cmds, "monitor session "+n+" source "+lane+" both")
			}
			cmds = append(cmds, "monitor session "+n+" destination "+laneNames(p)[0])
		case d.MirrorSource == 0 && p.MirrorFrom > 0:
			cmds = append(cmds, "no monitor session "+old)
		}
	}
	return cmds
}

func laneNames(p devicemodel.Port) []string {
	if len(p.Interfaces) > 0 {
		return p.Interfaces
	}
	return []string{p.IfName}
}

func containsString(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}
