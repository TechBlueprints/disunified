package sonic

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/TechBlueprints/disunified/internal/sshrun"
)

// FixtureRunner serves a captured collector run (docs/fixtures/sonic-*/
// collect.txt, collect.py's output scrubbed by scripts/sanitize-sonic.py)
// instead of a switch. `sudo config <group> --help` is answered from the
// captured help texts (config-help.txt beside the capture). Every write --
// one per line of a `bash -s` batch -- is recorded in Commands and applied
// to the capture's CONFIG_DB sections, so the next Collect reads it back,
// and the refusals SONiC itself makes are modelled as errors (a second
// untagged VLAN, VLAN config on a LAG member or a mirror destination, a
// missing VLAN or PortChannel), so a wrong order fails a test.
type FixtureRunner struct {
	// the capture split into its sections, and the text that was split
	split    map[string]string
	splitOf  string
	Fixture  string
	Help     map[string]string // "config interface --help" -> output
	Commands []string          // every write, in order, as sent (with sudo)
	Helps    []string          // the help commands Start ran

	KeyScripts []string // the authorized_keys rewrites, as sent
	FanScripts []string // the fancontrol rewrites, as sent (fixture_fan.go)
	// DieScripts are the die input's steps sent alone (fanDieCommand), and
	// DieSaves how many `config save` the fan scripts ran (fixture_fan.go).
	DieScripts []string
	DieSaves   int
	// CPUScripts are the kernel mirror's scripts, as sent, and CPURules the
	// iptables-restore input the last one loaded (nil: removed;
	// fixture_acl_cpu.go).
	CPUScripts []string
	CPURules   []string
	// BlockScripts are the blocked clients' kernel scripts, as sent, and
	// BlockMACs the chain's sources after the last one (fixture_block.go).
	BlockScripts []string
	BlockMACs    []string
	// SNMPYmlScripts are the /etc/sonic/snmp.yml rewrites, as sent; the
	// capture's snmp_yml section is the file (§10.1).
	SNMPYmlScripts []string
	// L2MCScripts are the IGMP scripts (igmp.go), as sent.
	L2MCScripts []string
	// SavedDangling are the L2MC rows that named an interface the switch
	// did not have (no PORT or PORTCHANNEL row) at a `config save`, which
	// writes them to config_db.json: a breakout leaves them (fixture_igmp.go).
	SavedDangling []string
	// CaclmgrdKeyErrors are the ACL_RULE writes caclmgrd would have died
	// on: every ACL_RULE event (a set or a delete) makes it read its table's
	// `type` from ACL_TABLE with no check, so a rule event while that table
	// is absent is a KeyError and the daemon exits (caclmgrd line 1285 on
	// 202511; reproduced on the DX010 2026-11-17, docs/drivers/sonic.md
	// §11.7.10).
	CaclmgrdKeyErrors []string
	// BGPFiles are the files loaded into FRR (bgp.go), as sent. BGPRefuse,
	// when set, is vtysh's complaint about a line: the load fails with it
	// and changes nothing.
	BGPFiles  []string
	BGPRefuse string
	// OSPFFiles are the ospfd files the driver started ospfd on (ospf.go),
	// as sent; the capture's frr_ospf section follows each start and stop.
	OSPFFiles []string
	// DHCPdConf is each interface's udhcpd config the driver's DHCP server
	// script last wrote (l3.go).
	DHCPdConf map[string]string
	// OrchL2 answers macACLCheckCommand: "0" (the default) as on every
	// image without the kit's sonic-swss 0003, "1" as on one with it (both
	// read on the DX010, docs/drivers/sonic.md §11.7.8). With "1",
	// orchagent's verdict takes L2 tables and their MAC rules.
	OrchL2 string
	// OrchL2MCFix answers l2mcFixCheckCommand: "0" (the default) as on every
	// image without the kit's sonic-swss 0004, "1" as on one with it. On an
	// image without it (and l2mcd enabled) orchagent's bridge port removal
	// is modelled (fixture_igmp.go): refused while L2MC members still name
	// the port, the bridge port left admin down, and reused as it is by the
	// next VLAN added -- recorded in Stranded, which a test expects empty.
	OrchL2MCFix string
	// L2MCLeaked are the ports whose L2MC count orchagent leaked (the
	// 2026-11-14 state of the DX010's cage 9): their bridge port removal is
	// refused for good.
	L2MCLeaked map[string]bool
	// Stranded are the interfaces a VLAN add reached while their bridge
	// port was refused and admin down, in order.
	Stranded []string
	// l2mcPending: the static rows of these interfaces were deleted in this
	// batch, and l2mcd's deletes have not reached orchagent yet.
	l2mcPending map[string]bool
	// bpRefused: orchagent refused the bridge port removal; it is admin down.
	bpRefused map[string]bool
	// DialFails makes a runner from Dial fail its first command, as a
	// switch that does not answer at the new address would.
	DialFails bool
	// ChronyAfterOnoffline is the chrony sections `chronyc onoffline` leads
	// to (chrony-synced.txt); "" leaves them as they are, as when there is
	// still no route to the sources.
	ChronyAfterOnoffline string
	// RebootErr is what `sudo reboot` returns once sent: nil, or the error
	// sshrun gives when the reboot takes the session down first (or a real
	// failure). Closes counts Close calls.
	RebootErr error
	Closes    int
	Dials     []string // the addresses Dial was asked for

	// promote is net.ipv4.conf.<iface>.promote_secondaries as written by the
	// driver (0 on SONiC by default: removing a subnet's primary address
	// removes its secondaries too). IgnorePromote makes the write a no-op,
	// for the path where the switch loses the new address anyway.
	promote       map[string]bool
	IgnorePromote bool

	// VLANNetdevs models vlanmgrd's kernel half of `config vlan add|del`:
	// a new VLAN's Vlan<id> netdev appears in the addr section at the
	// Bridge's MTU (vlanNetdev), so the next collect sees it at 9100 as the
	// switch does. Off by default: the recorded replays of runs before
	// 2026-11-15 hold the commands their bridge wrote, none of which met a
	// netdev made in the same run (docs/drivers/sonic.md §11.29.4).
	VLANNetdevs bool

	// Zones answers zonesCommand: the switch's zone list with each zone's
	// POSIX rule (zones.txt beside the capture, through sanitize-sonic.py).
	Zones     string
	ZoneReads int // how often the zone list was read
	// SfpRead answers sfpReadCommand: a capture of the driver's sfputil
	// read (presence, then the EEPROM of the present cages xcvrd has not
	// read). Empty = the switch has no working sfputil (the VS).
	SfpRead  string
	SfpReads []string // the scripts run
	// CounterResends are the oids each counterRepairCommand re-sent to
	// syncd (counters_repair.go). CountersAfterResend, when set, is the
	// COUNTERS_DB hash a re-sent port then has (a port's hash captured
	// after such a re-send); nil leaves COUNTERS_DB as it was (unmodelled).
	CounterResends      [][]string
	CountersAfterResend map[string]string
	// LEDWorks models a platform whose API sets the chassis status LED (the
	// DX010); otherwise LED writes fail as on the VS, whose platform API
	// raises FileNotFoundError for its chassis metadata. LED is the colour
	// last set.
	LEDWorks bool
	LED      string

	// disunified-l2d (fixture_l2.go): L2Files are the files written, by
	// path; L2Scripts the disunified-l2 scripts as sent; Builds the mstpd
	// builds started. BuildFails makes the build fail; STPCutsUplink makes
	// a fresh connection fail once spanning tree is on (the dead-man path).
	L2Files   map[string]string
	L2Scripts []string
	// Recoveries: the interfaces each port-recovery asked disunified-l2d to
	// release (STATE_DB DUI_PORT_RECOVERY rows), in order.
	Recoveries    []string
	Builds        int
	BuildFails    bool
	STPCutsUplink bool

	// HeldLAGs are the PortChannels orchagent still holds: deleted from
	// CONFIG_DB while an ACL table bound them, which `config portchannel
	// del` does not check and orchagent's removeLag refuses ("Failed to
	// remove ref count 1 LAG"), retried until no table binds it (the DX010,
	// 2026-11-15, sonic.md §11.25; orchACL releases them).
	HeldLAGs map[string]bool

	// The VLANs' STP instances in the chip (fixture_stpwait.go, §11.44):
	// a VLAN `config vlan add` makes is in the default instance until a
	// stpMapWait line has seen disunified-l2d map it. UnmappedJoins are
	// the memberships added to such a VLAN where l2d runs spanning tree
	// ("Vlan<id> <interface>"): each forwarded in the chip whatever mstpd
	// held. L2dMapsNothing makes the wait time out (l2d not running).
	stpDefault     map[string]bool
	UnmappedJoins  []string
	L2dMapsNothing bool
	// HoldPatch: the capture's image has sonic-swss 0006, so orchagent
	// publishes a holding instance while CONFIG_DB's hold row is on (§11.45).
	HoldPatch bool
	Nudges    int // l2dNudge lines run

	mu sync.Mutex // Run may be called from the locate blink's goroutine
}

// Recorded is a copy of Commands, safe while a blink is running.
func (f *FixtureRunner) Recorded() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.Commands...)
}

var (
	promoteRe = regexp.MustCompile(`^echo 1 \| sudo tee /proc/sys/net/ipv4/conf/(\S+)/promote_secondaries >/dev/null$`)
	verifyRe  = regexp.MustCompile(`^ip -4 -o addr show dev (\S+) \| grep -q ' (\S+)/(\d+) '$`)
	ledRe     = regexp.MustCompile(`^sudo python3 -c 'import sys; from sonic_platform\.platform import Platform; sys\.exit\(0 if Platform\(\)\.get_chassis\(\)\.set_status_led\("(green|off)"\) else 1\)'$`)
)

// Dial is the fixture's Collector.Redial: a runner for the switch at host,
// sharing this capture (it is the same switch).
func (f *FixtureRunner) Dial(host string) sshrun.Runner {
	f.Dials = append(f.Dials, host)
	return &dialled{f: f, host: host}
}

type dialled struct {
	f    *FixtureRunner
	host string
}

func (d *dialled) Run(ctx context.Context, command, stdin string) (string, error) {
	if d.f.STPCutsUplink && command == l2CheckCommand {
		return "", fmt.Errorf("ssh dial %s:22: i/o timeout", d.host)
	}
	if command == "true" && d.f.DialFails {
		return "", fmt.Errorf("ssh dial %s:22: i/o timeout", d.host)
	}
	if command == "true" {
		return "", nil
	}
	return d.f.Run(ctx, command, stdin)
}

func (d *dialled) Close() error { return nil }

// NewFixtureRunner loads a capture file and, when present, the help texts
// beside it, with FEATURE|dhcp_relay as this build holds it on a switch
// that relays nothing: disabled (dhcp_relay.go). Every capture before
// 2026-11-24 has the image's enabled, which the driver's first reconcile
// turns off; the tests of other features start after that, as CurrentL2d
// starts a replay after the l2d install. NewRawFixtureRunner keeps the
// capture as taken.
func NewFixtureRunner(path string) (*FixtureRunner, error) {
	f, err := NewRawFixtureRunner(path)
	if err != nil {
		return nil, err
	}
	if f.table("cfg_feature")["FEATURE|"+dhcpRelayFeature]["state"] == "enabled" {
		if err := f.featureState(dhcpRelayFeature, "disabled"); err != nil {
			return nil, err
		}
	}
	return f, nil
}

// NewRawFixtureRunner loads a capture file as taken and, when present, the
// help texts beside it.
func NewRawFixtureRunner(path string) (*FixtureRunner, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	f := &FixtureRunner{Fixture: string(b), Help: map[string]string{}, L2Files: map[string]string{}}
	if h, err := os.ReadFile(filepath.Join(filepath.Dir(path), "config-help.txt")); err == nil {
		for name, body := range sections(string(h)) {
			f.Help[name] = body
		}
	}
	if z, err := os.ReadFile(filepath.Join(filepath.Dir(path), "zones.txt")); err == nil {
		f.Zones = string(z)
	}
	return f, nil
}

// Run implements sshrun.Runner.
func (f *FixtureRunner) Run(_ context.Context, command, stdin string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case command == collectCommand:
		return f.Fixture, nil
	case command == sfpReadCommand:
		f.SfpReads = append(f.SfpReads, stdin)
		if f.SfpRead == "" {
			return "", fmt.Errorf("sfputil: no capture")
		}
		return f.SfpRead, nil
	case command == counterRepairCommand:
		f.Commands = append(f.Commands, command)
		return f.resendCounters(stdin)
	case command == zonesCommand:
		f.ZoneReads++
		if f.Zones == "" {
			return "", fmt.Errorf("timedatectl: no zones")
		}
		return f.Zones, nil
	case strings.HasPrefix(command, "sudo config ") && strings.HasSuffix(command, " --help"):
		f.Helps = append(f.Helps, command)
		body, ok := f.Help[strings.TrimPrefix(command, "sudo ")]
		if !ok {
			return "", fmt.Errorf("%s: no such command", command)
		}
		return body, nil
	case command == keysCommand:
		f.Commands = append(f.Commands, command)
		f.KeyScripts = append(f.KeyScripts, stdin)
		return "", f.applyKeys(stdin)
	case command == l2Command:
		f.Commands = append(f.Commands, command)
		f.L2Scripts = append(f.L2Scripts, stdin)
		return "", f.applyL2(stdin)
	case command == mstpdBuildCommand:
		f.Commands = append(f.Commands, command)
		f.Builds++
		return "", f.buildMstpd(stdin)
	case command == hostapdBuildCommand:
		f.Commands = append(f.Commands, command)
		f.Builds++
		return "", f.buildHostapd(stdin)
	case command == l2mcFixCheckCommand:
		if f.OrchL2MCFix == "" {
			return "0\n", nil
		}
		return f.OrchL2MCFix + "\n", nil
	case command == macACLCheckCommand:
		if f.OrchL2 == "" {
			return "0\n", nil
		}
		return f.OrchL2 + "\n", nil
	case command == l2CheckCommand:
		return f.l2Check(), nil
	case command == l2DeadmanCancel:
		f.Commands = append(f.Commands, command)
		if f.STPCutsUplink {
			return "", fmt.Errorf("ssh: i/o timeout")
		}
		in := f.l2Inst()
		in.Deadman = "inactive"
		f.setL2Inst(in)
		return "", nil
	case command == l2mcCommand:
		f.Commands = append(f.Commands, command)
		f.L2MCScripts = append(f.L2MCScripts, stdin)
		return "", f.applyL2MCScript(stdin)
	case command == aclCPUCommand:
		f.Commands = append(f.Commands, command)
		f.CPUScripts = append(f.CPUScripts, stdin)
		return "", f.applyCPUScript(stdin)
	case command == macBlockCommand:
		f.Commands = append(f.Commands, command)
		f.BlockScripts = append(f.BlockScripts, stdin)
		return "", f.applyBlockScript(stdin)
	case command == fanCommand:
		f.Commands = append(f.Commands, command)
		f.FanScripts = append(f.FanScripts, stdin)
		return "", f.applyFan(stdin)
	case command == fanDieCommand:
		f.Commands = append(f.Commands, command)
		f.DieScripts = append(f.DieScripts, stdin)
		return "", f.applyDie(stdin)
	case command == ospfStartCommand:
		f.Commands = append(f.Commands, command)
		f.OSPFFiles = append(f.OSPFFiles, stdin)
		f.UseSection("frr_ospf", "running\nconf "+sha256Hex(stdin))
		return "", nil
	case command == ospfStopCommand:
		f.Commands = append(f.Commands, command)
		f.UseSection("frr_ospf", "")
		return "", nil
	case command == bgpCommand:
		f.Commands = append(f.Commands, command)
		f.BGPFiles = append(f.BGPFiles, stdin)
		return "", f.loadBGP(stdin)
	case command == snmpYmlCommand:
		f.Commands = append(f.Commands, command)
		f.SNMPYmlScripts = append(f.SNMPYmlScripts, stdin)
		return "", f.applySNMPYml(stdin)
	case strings.HasPrefix(command, "sudo sonic-db-cli STATE_DB hset 'DUI_PORT_RECOVERY|"):
		f.Commands = append(f.Commands, command)
		for _, c := range strings.Split(command, " && ") {
			w := strings.Fields(c)
			if len(w) != 8 || w[3] != "hset" || w[5] != "at" || w[7] != ">/dev/null" {
				return "", fmt.Errorf("%s: not a recovery row", c)
			}
			f.Recoveries = append(f.Recoveries, strings.TrimSuffix(strings.TrimPrefix(w[4], "'DUI_PORT_RECOVERY|"), "'"))
		}
		return "", nil
	case command == batchCommand:
		out := ""
		var putBack []string
		for _, line := range strings.Split(stdin, "\n") {
			line = strings.TrimSpace(line)
			if line == "" || line == "set -e" {
				continue
			}
			if line == "echo "+batchSaving {
				out += batchSaving + "\n"
				continue
			}
			if line == "echo "+batchDone {
				out += batchDone + "\n"
				continue
			}
			if line == putBackDone {
				putBack = nil
				continue
			}
			if m := putBackRe.FindStringSubmatch(line); m != nil {
				putBack = strings.Split(strings.ReplaceAll(m[1], `'\''`, "'"), "; ")
				continue
			}
			if err := f.apply(line); err != nil {
				for _, l := range putBack { // the shell's exit trap
					if perr := f.apply(strings.TrimSuffix(l, " >/dev/null 2>&1")); perr != nil {
						return out, fmt.Errorf("exit trap: %s: %w", l, perr)
					}
				}
				f.batchEnded()
				return out, fmt.Errorf("%s: %w", line, err) // set -e: the batch stops here
			}
		}
		f.batchEnded()
		return out, nil
	}
	return "", f.apply(command)
}

func (f *FixtureRunner) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Closes++
	return nil
}

// --- the capture's CONFIG_DB ---

// sections is the capture split once per change of its text: the simulated
// orchagent looks tables up for every rule it checks.
func (f *FixtureRunner) sections() map[string]string {
	if f.split == nil || f.splitOf != f.Fixture {
		f.split, f.splitOf = sections(f.Fixture), f.Fixture
	}
	return f.split
}

func (f *FixtureRunner) table(sec string) table {
	t, err := parseTable(sec, f.sections()[sec])
	if err != nil || t == nil {
		return table{}
	}
	return t
}

// setTable re-renders a section in collect.py's layout.
func (f *FixtureRunner) setTable(sec string, t table) {
	keys := make([]string, 0, len(t))
	for k := range t {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	if len(keys) == 0 {
		b.WriteString("{}\n")
	} else {
		b.WriteString("{\n")
		for i, k := range keys {
			if i > 0 {
				b.WriteString(",\n")
			}
			kj, _ := json.Marshal(k)
			b.Write(kj)
			b.WriteString(": ")
			b.WriteString(pyDict(t[k]))
		}
		b.WriteString("\n}\n")
	}
	head := "@@@ " + sec + "\n"
	i := strings.Index(f.Fixture, head)
	if i < 0 {
		return
	}
	rest := f.Fixture[i+len(head):]
	j := strings.Index(rest, "@@@ ")
	if j < 0 {
		return
	}
	f.Fixture = f.Fixture[:i] + head + b.String() + rest[j:]
}

// pyDict renders a field map as Python's json.dumps(sort_keys=True) does.
func pyDict(m map[string]string) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		kj, _ := json.Marshal(k)
		vj, _ := json.Marshal(m[k])
		parts = append(parts, string(kj)+": "+string(vj))
	}
	return "{" + strings.Join(parts, ", ") + "}"
}

func (f *FixtureRunner) update(sec string, fn func(table) error) error {
	t := f.table(sec)
	if err := fn(t); err != nil {
		return err
	}
	f.setTable(sec, t)
	return nil
}

func (f *FixtureRunner) hasPort(p string) bool { _, ok := f.table("cfg_port")["PORT|"+p]; return ok }

func (f *FixtureRunner) hasVLANConfig(iface string) bool {
	for k := range f.table("cfg_vlan_member") {
		if strings.HasSuffix(k, "|"+iface) {
			return true
		}
	}
	return false
}

func (f *FixtureRunner) lagOf(iface string) string {
	for k := range f.table("cfg_lag_member") {
		parts := strings.Split(k, "|")
		if len(parts) == 3 && parts[2] == iface {
			return parts[1]
		}
	}
	return ""
}

// lagMTU is a PortChannel's MTU (SONiC's default 9100 when unset).
func (f *FixtureRunner) lagMTU(pc string) string {
	if m := f.table("cfg_lag")["PORTCHANNEL|"+pc]["mtu"]; m != "" {
		return m
	}
	return "9100"
}

// portMTU is a port's MTU: CONFIG_DB's, else APPL_DB's (the L2 preset sets none).
func (f *FixtureRunner) portMTU(p string) string {
	if m := f.table("cfg_port")["PORT|"+p]["mtu"]; m != "" {
		return m
	}
	if m := f.table("appl_port")["PORT_TABLE:"+p]["mtu"]; m != "" {
		return m
	}
	return "9100"
}

func (f *FixtureRunner) isMirrorDst(iface string) bool {
	for _, v := range f.table("cfg_mirror") {
		if v["dst_port"] == iface {
			return true
		}
	}
	return false
}

// putBackRe is putBackTrap's line.
var putBackRe = regexp.MustCompile(`^trap 'set \+e; (.*)' EXIT$`)

// apply records one write and applies it to the capture.
func (f *FixtureRunner) apply(line string) error {
	f.Commands = append(f.Commands, line)
	if m := promoteRe.FindStringSubmatch(line); m != nil {
		if !f.IgnorePromote {
			if f.promote == nil {
				f.promote = map[string]bool{}
			}
			f.promote[m[1]] = true
		}
		return nil
	}
	if m := ledRe.FindStringSubmatch(line); m != nil {
		if !f.LEDWorks {
			return fmt.Errorf("exit status 1: Traceback (most recent call last): ... FileNotFoundError: Metadata file /etc/sonic/vs_chassis_metadata.json not found")
		}
		f.LED = m[1]
		return nil
	}
	if m := verifyRe.FindStringSubmatch(line); m != nil {
		if !f.hasKernelAddress(m[1], m[2], m[3]) {
			return fmt.Errorf("exit status 1") // grep -q found nothing
		}
		return nil
	}
	w := shellWords(line)
	if len(w) > 0 && w[0] == "sudo" {
		w = w[1:]
	}
	at := func(i int) string {
		if i < len(w) {
			return w[i]
		}
		return ""
	}
	cmd := strings.Join(w[:min(len(w), 3)], " ")
	if ok, err := f.ipv6Write(line, w); ok {
		return err
	}
	if ok, err := f.portFeatWrite(w); ok {
		return err
	}
	if len(w) == 5 && w[0] == "python3" && w[1] == "-c" && w[3] == "disunified-l2mc" {
		// l2mcArgCommand: the IGMP script's ops from inside a port batch.
		var ops []l2mcOp
		if err := json.Unmarshal([]byte(w[4]), &ops); err != nil {
			return err
		}
		return f.applyL2MCOps(ops)
	}
	if ok, err := f.l3Write(w); ok {
		return err
	}
	if ok, err := f.krouteWrite(w); ok {
		return err
	}
	switch {
	case len(w) >= 2 && w[0] == "config" && w[1] == "save":
		f.SavedDangling = append(f.SavedDangling, f.danglingL2MC()...)
		return nil
	case len(w) == 2 && w[0] == "chronyc" && w[1] == "onoffline":
		if f.ChronyAfterOnoffline != "" {
			sec := sections(f.ChronyAfterOnoffline)
			f.UseSection("chrony_sources", sec["chrony_sources"])
			f.UseSection("chrony_activity", sec["chrony_activity"])
		}
		return nil
	case len(w) == 1 && w[0] == "reboot":
		return f.RebootErr
	case len(w) == 1 && w[0] == "true":
		return nil
	case len(w) == 7 && cmd == "ip link set" && w[3] == "dev" && w[5] == "mtu":
		return f.kernelMTU(w[4], w[6])
	case strings.HasPrefix(cmd, "config ntp") || strings.HasPrefix(cmd, "config syslog") || cmd == "config snmp community" ||
		cmd == "config dns nameserver" || strings.HasPrefix(cmd, "config route") || cmd == "config interface ip" ||
		(len(w) >= 3 && w[0] == "config" && w[1] == "spanning-tree" && w[2] != "interface"):
		return f.applyDevice(w)

	case fdbWaitPort(w) != "":
		return f.fdbWaited(fdbWaitPort(w))
	case isolationWaitPort(w) != "":
		return f.isolationWaited(isolationWaitPort(w))
	case bridgeWaitPort(w) != "":
		return f.bridgeWaited(bridgeWaitPort(w))
	case stpDownPorts(w) != nil:
		return f.stpDownWaited(stpDownPorts(w))
	case stpWaitVLANs(w) != nil:
		return f.stpWaited(stpWaitVLANs(w))
	case line == l2dNudge:
		f.Nudges++
		return nil
	case len(w) == 4 && w[0] == "sonic-db-cli" && w[1] == "CONFIG_DB" && w[2] == "del" && strings.HasPrefix(w[3], "L2MC"):
		return f.l2mcDel(w[3])
	case len(w) == 5 && cmd == "config feature state":
		return f.featureState(w[3], w[4])
	case len(w) >= 4 && w[0] == "sonic-db-cli" && w[1] == "CONFIG_DB" && (strings.HasPrefix(w[3], "ACL_TABLE_TYPE|") || w[3] == flexACLKey):
		return f.aclCountWrite(w)
	case len(w) >= 4 && w[0] == "sonic-db-cli" && w[1] == "CONFIG_DB" && strings.HasPrefix(w[3], "ACL_RULE|"):
		return f.aclRuleWrite(w)
	case len(w) >= 5 && w[0] == "sonic-db-cli" && w[1] == "CONFIG_DB" && strings.HasPrefix(w[3], "ACL_TABLE|"):
		return f.aclTablePorts(w)
	case cmd == "config acl add" && at(3) == "table":
		return f.aclAddTable(w[4:])
	case cmd == "config acl remove" && at(3) == "table":
		return f.aclRemoveTable(w[4:])

	case strings.TrimPrefix(line, "sudo ") == holdOutCommand || strings.TrimPrefix(line, "sudo ") == holdBackCommand:
		in := f.l2Inst()
		if in.Hold == nil {
			return fmt.Errorf("unmodelled: STP_EXTERNAL without a hold section")
		}
		in.Hold.Running = ""
		if strings.TrimPrefix(line, "sudo ") == holdBackCommand {
			in.Hold.Running = "enabled"
		}
		f.setL2Inst(in)
		return nil
	case len(w) >= 5 && w[0] == "sonic-db-cli" && w[1] == "CONFIG_DB" && (w[2] == "hset" || w[2] == "hdel"):
		key := w[3]
		if key == "NTP|global" {
			// chrony's source interface (§10.6); hostcfgd regenerates
			// chrony.conf. 202505 has no CLI for it.
			set := w[2] == "hset" && len(w) == 6
			if !set && !(w[2] == "hdel" && len(w) == 5) || w[4] != "src_intf" {
				return fmt.Errorf("unmodelled NTP|global write")
			}
			return f.update("cfg_ntp_global", func(t table) error {
				if t[key] == nil {
					return fmt.Errorf("unmodelled: NTP|global absent")
				}
				if set {
					t[key]["src_intf"] = w[5]
				} else {
					delete(t[key], "src_intf")
				}
				return nil
			})
		}
		if pc, ok := strings.CutPrefix(key, "PORTCHANNEL|"); ok {
			// The probed way to set a PortChannel's MTU, and the LACP fields
			// the driver brings in line on a PortChannel made without them.
			fv := w[4:]
			if w[2] == "hdel" && len(fv) == 1 && fv[0] == "learn_mode" {
				return f.update("cfg_lag", func(t table) error {
					if t[key] == nil {
						return fmt.Errorf("%s does not exist", pc)
					}
					delete(t[key], "learn_mode")
					return nil
				})
			}
			if w[2] != "hset" || len(fv)%2 != 0 {
				return fmt.Errorf("unmodelled PORTCHANNEL write")
			}
			for i := 0; i < len(fv); i += 2 {
				if fv[i] != "mtu" && fv[i] != "fast_rate" && fv[i] != "min_links" && fv[i] != "learn_mode" {
					return fmt.Errorf("unmodelled PORTCHANNEL field %s", fv[i])
				}
			}
			return f.update("cfg_lag", func(t table) error {
				if t[key] == nil {
					return fmt.Errorf("%s does not exist", pc)
				}
				for i := 0; i < len(fv); i += 2 {
					t[key][fv[i]] = fv[i+1]
				}
				return nil
			})
		}
		if v, ok := strings.CutPrefix(key, "VLAN|"); ok {
			// A VLAN's MTU. vlanmgrd passes it to APPL_DB and orchagent's
			// router interface, never to the kernel netdev (a TODO in
			// cfgmgr/vlanmgr.cpp, 202505 and 202511): the addr section
			// keeps Vlan<id> at its MTU.
			if w[2] != "hset" || len(w) != 6 || w[4] != "mtu" {
				return fmt.Errorf("unmodelled VLAN write")
			}
			return f.update("cfg_vlan", func(t table) error {
				if t[key] == nil {
					return fmt.Errorf("Vlan %s does not exist", v)
				}
				t[key]["mtu"] = w[5]
				return nil
			})
		}
		if key == "MGMT_PORT|eth0" {
			if w[2] != "hset" || len(w) != 8 || w[4] != "alias" || w[6] != "admin_status" {
				return fmt.Errorf("unmodelled MGMT_PORT write")
			}
			return f.update("cfg_mgmt", func(t table) error {
				t[key] = map[string]string{w[4]: w[5], w[6]: w[7]}
				return nil
			})
		}
		if n, ok := strings.CutPrefix(key, "MIRROR_SESSION|"); ok {
			// A row written past the 202511 CLI's gate (by hand, or by the
			// driver before §11.8's re-run showed orchagent never binds the
			// source port): CONFIG_DB takes it as the CLI would have.
			if w[2] != "hset" || len(w) < 6 || len(w)%2 != 0 {
				return fmt.Errorf("unmodelled MIRROR_SESSION write")
			}
			return f.update("cfg_mirror", func(t table) error {
				row := map[string]string{}
				for i := 4; i+1 < len(w); i += 2 {
					row[w[i]] = w[i+1]
				}
				t["MIRROR_SESSION|"+n] = row
				return nil
			})
		}
		if !strings.HasPrefix(key, "PORT|") || !f.hasPort(strings.TrimPrefix(key, "PORT|")) {
			return fmt.Errorf("unexpected key %q", key)
		}
		return f.update("cfg_port", func(t table) error {
			if w[2] == "hset" {
				t[key][w[4]] = at(5)
			} else {
				delete(t[key], w[4])
			}
			return nil
		})

	case cmd == "config interface startup" || cmd == "config interface shutdown":
		return f.portField(at(3), "admin_status", map[string]string{"startup": "up", "shutdown": "down"}[w[2]])
	case cmd == "config interface speed":
		if err := f.laneSpeedOK(at(3), at(4)); err != nil {
			return err
		}
		return f.portField(at(3), "speed", at(4))
	case cmd == "config interface breakout":
		return f.breakout(w[3:])
	case cmd == "config clock timezone":
		return f.timezone(at(3))
	case len(w) == 3 && w[0] == "config" && w[1] == "hostname":
		return f.hostname(w[2])
	case len(w) == 3 && w[0] == "systemctl" && w[1] == "restart" && w[2] == "rsyslog-config":
		return f.rsyslogConfig()
	case cmd == "config interface fec":
		// portconfig checks the mode against STATE_DB's supported_fecs and
		// prints the refusal to stdout, exit 1 (the DX010, FC on a QSFP28
		// cage: "fec fc is not in ['none', 'rs']").
		if sup := f.table("state_port")["PORT_TABLE|"+at(3)]["supported_fecs"]; sup != "" {
			var q []string
			ok := false
			for _, m := range strings.Split(sup, ",") {
				q = append(q, "'"+m+"'")
				ok = ok || m == at(4)
			}
			if !ok {
				return fmt.Errorf("fec %s is not in [%s]", at(4), strings.Join(q, ", "))
			}
		}
		return f.portField(at(3), "fec", at(4))
	case cmd == "config interface autoneg":
		return f.portField(at(3), "autoneg", map[string]string{"enabled": "on", "disabled": "off"}[at(4)])
	case cmd == "config interface mtu":
		if strings.HasPrefix(at(3), "PortChannel") {
			return fmt.Errorf("Invalid port %s", at(3)) // probed: the PortChannel's MTU is a CONFIG_DB write
		}
		if f.lagOf(at(3)) != "" {
			return fmt.Errorf("Error: 'interface_name' is in portchannel!") // probed: any value, any member
		}
		return f.portField(at(3), "mtu", at(4))

	case cmd == "config vlan add":
		ids := []string{at(3)}
		if at(3) == "-m" {
			ids = strings.Split(at(4), ",")
		}
		if err := f.update("cfg_vlan", func(t table) error {
			for _, id := range ids {
				k := "VLAN|Vlan" + id
				if _, ok := t[k]; ok {
					return fmt.Errorf("Vlan%s already exists", id)
				}
				t[k] = map[string]string{"vlanid": id}
			}
			return nil
		}); err != nil {
			return err
		}
		for _, id := range ids {
			if err := f.vlanNetdev(id, true); err != nil {
				return err
			}
			f.vlanMade(id)
		}
		return nil

	case cmd == "config vlan del":
		ids := []string{at(3)}
		if at(3) == "-m" {
			ids = strings.Split(at(4), ",")
		}
		return f.vlanDel(ids)

	case cmd == "config vlan member":
		return f.vlanMember(w[3:])

	case cmd == "config portchannel add":
		// sonic-utilities 202505 add_portchannel: --min-links defaults to
		// 1 (range 1..1024), --fast-rate to false (true|false), both written.
		fields := map[string]string{"admin_status": "up", "lacp_key": "auto", "fast_rate": "false", "min_links": "1", "mtu": "9100"}
		for rest := w[4:]; len(rest) > 0; rest = rest[2:] {
			if len(rest) < 2 {
				return fmt.Errorf("option %s requires an argument", rest[0])
			}
			switch v := rest[1]; rest[0] {
			case "--fast-rate":
				if v = strings.ToLower(v); v != "true" && v != "false" {
					return fmt.Errorf("invalid value for --fast-rate: %s", rest[1])
				}
				fields["fast_rate"] = v
			case "--min-links":
				if n := atoi(v); n < 1 || n > 1024 {
					return fmt.Errorf("invalid value for --min-links: %s", v)
				}
				fields["min_links"] = v
			default:
				return fmt.Errorf("no such option: %s", rest[0])
			}
		}
		return f.update("cfg_lag", func(t table) error {
			k := "PORTCHANNEL|" + at(3)
			if _, ok := t[k]; ok {
				return fmt.Errorf("%s already exists", at(3))
			}
			t[k] = fields
			return nil
		})
	case cmd == "config portchannel del":
		pc := at(3)
		for k := range f.table("cfg_lag_member") {
			if strings.Contains(k, "|"+pc+"|") {
				return fmt.Errorf("%s has members", pc)
			}
		}
		if f.hasVLANConfig(pc) {
			return fmt.Errorf("%s has vlan config", pc)
		}
		if f.routerIface(pc) {
			// Not refused by the CLI itself, but the address rows would
			// dangle (PORTCHANNEL_INTERFACE names the PortChannel): the
			// driver removes the address first, and this holds it to that.
			return fmt.Errorf("%s still has an address", pc)
		}
		// Not refused either while an ACL table binds it (the CLI does not
		// look at ACL_TABLE, the DX010 2026-11-15): the table keeps the
		// name and orchagent keeps the LAG.
		if len(f.aclTablesBinding(pc)) > 0 {
			if f.HeldLAGs == nil {
				f.HeldLAGs = map[string]bool{}
			}
			f.HeldLAGs[pc] = true
		}
		return f.update("cfg_lag", func(t table) error { delete(t, "PORTCHANNEL|"+pc); return nil })
	case cmd == "config portchannel member":
		pc, p := at(4), at(5)
		if _, ok := f.table("cfg_lag")["PORTCHANNEL|"+pc]; !ok {
			return fmt.Errorf("%s does not exist", pc)
		}
		k := "PORTCHANNEL_MEMBER|" + pc + "|" + p
		switch at(3) {
		case "add":
			if !f.hasPort(p) {
				return fmt.Errorf("%s is not a port", p)
			}
			if f.hasVLANConfig(p) {
				return fmt.Errorf("%s Interface configured as VLAN_MEMBER under vlan", p)
			}
			if cur := f.lagOf(p); cur != "" {
				return fmt.Errorf("%s is already a member of %s", p, cur)
			}
			if f.portMTU(p) != f.lagMTU(pc) {
				return fmt.Errorf("Port MTU of %s is different than the %s MTU size", p, pc) // seen live, 2026-10-27
			}
			// get_port_acl_binding: a port an ACL table binds cannot join
			// (seen live on the DX010, 2026-11-02, with the driver's own
			// two tables bound to every port; the bridge's log of it is the
			// text below).
			if bound := f.aclTablesBinding(p); len(bound) > 0 {
				return fmt.Errorf("Usage: config portchannel member add [OPTIONS] <portchannel_name> <port_name>\nError: Port %s is already bound to following ACL_TABLES: ['%s']", p, strings.Join(bound, "', '"))
			}
			return f.update("cfg_lag_member", func(t table) error { t[k] = map[string]string{"NULL": "NULL"}; return nil })
		case "del":
			if _, ok := f.table("cfg_lag_member")[k]; !ok {
				return fmt.Errorf("%s is not a member of %s", p, pc)
			}
			return f.update("cfg_lag_member", func(t table) error { delete(t, k); return nil })
		}

	case len(w) >= 7 && cmd == "config mirror_session span" && w[3] == "add":
		name, dst, src, dir := w[4], w[5], w[6], at(7)
		// 202511's gate (is_port_mirror_capability_supported): the SAI's
		// PORT_INGRESS/EGRESS_MIRROR_CAPABLE flags, absent on 202505.
		for _, k := range []string{"PORT_INGRESS_MIRROR_CAPABLE", "PORT_EGRESS_MIRROR_CAPABLE"} {
			if v, ok := f.table("state_switch_cap")["SWITCH_CAPABILITY|switch"][k]; ok && v != "true" {
				return fmt.Errorf("Error: Port mirror direction '%s' is not supported by the ASIC", dir)
			}
		}
		if _, ok := f.table("cfg_mirror")["MIRROR_SESSION|"+name]; ok {
			return fmt.Errorf("session %s already exists", name)
		}
		if f.hasVLANConfig(dst) {
			return fmt.Errorf("Error: Destination Interface %s has vlan config", dst)
		}
		if f.lagOf(dst) != "" {
			return fmt.Errorf("Error: Destination Interface %s is a portchannel member", dst)
		}
		return f.update("cfg_mirror", func(t table) error {
			t["MIRROR_SESSION|"+name] = map[string]string{"type": "SPAN", "dst_port": dst, "src_port": src, "direction": strings.ToUpper(dir)}
			return nil
		})
	case cmd == "config mirror_session remove":
		k := "MIRROR_SESSION|" + at(3)
		if _, ok := f.table("cfg_mirror")[k]; !ok {
			return fmt.Errorf("session %s does not exist", at(3))
		}
		return f.update("cfg_mirror", func(t table) error { delete(t, k); return nil })

	case cmd == "config interface storm-control":
		p, typ := at(4), at(5)
		if !f.hasPort(p) {
			return fmt.Errorf("%s is not a port", p)
		}
		k := "PORT_STORM_CONTROL|" + p + "|" + typ
		return f.update("cfg_storm", func(t table) error {
			switch at(3) {
			case "add":
				if _, err := strconv.Atoi(at(6)); err != nil {
					return fmt.Errorf("bad kbps %q", at(6))
				}
				t[k] = map[string]string{"kbps": at(6)}
			case "del":
				if _, ok := t[k]; !ok {
					return fmt.Errorf("no %s storm control on %s", typ, p)
				}
				delete(t, k)
			}
			return nil
		})

	case cmd == "config spanning-tree interface":
		if _, ok := f.table("cfg_feature")["FEATURE|stp"]; !ok {
			return fmt.Errorf("STP is not available on this image")
		}
		var field, value, p string
		switch at(3) {
		case "bpdu_guard", "portfast":
			field, value, p = at(3), strconv.FormatBool(at(4) == "enable"), at(5)
		case "enable", "disable":
			field, value, p = "enabled", strconv.FormatBool(at(3) == "enable"), at(4)
		default:
			return fmt.Errorf("unmodelled: %s", line)
		}
		return f.update("cfg_stp", func(t table) error {
			k := "STP_PORT|" + p
			if t[k] == nil {
				t[k] = map[string]string{}
			}
			t[k][field] = value
			return nil
		})
	}
	return fmt.Errorf("unmodelled write: %s", line)
}

func (f *FixtureRunner) portField(p, field, value string) error {
	if !f.hasPort(p) {
		return fmt.Errorf("Interface name %s is invalid", p)
	}
	if value == "" {
		return fmt.Errorf("bad value for %s", field)
	}
	return f.update("cfg_port", func(t table) error { t["PORT|"+p][field] = value; return nil })
}

// vlanMember: add|del [-u] [-m] [-e] <vid or list> <port>. -m takes a
// comma list of VLANs for the one port; -e turns the list into "every
// existing VLAN except these". Each VLAN is applied as the single form
// would be, so the same refusals hold.
func (f *FixtureRunner) vlanMember(args []string) error {
	if len(args) < 3 {
		return fmt.Errorf("usage")
	}
	op := args[0]
	untagged, multi, except := false, false, false
	rest := args[1:]
	for len(rest) > 0 && strings.HasPrefix(rest[0], "-") {
		switch rest[0] {
		case "-u":
			untagged = true
		case "-m":
			multi = true
		case "-e":
			except = true
		default:
			return fmt.Errorf("unknown flag %s", rest[0])
		}
		rest = rest[1:]
	}
	if len(rest) != 2 {
		return fmt.Errorf("usage")
	}
	port := rest[1]
	ids := []string{rest[0]}
	if multi {
		ids = strings.Split(rest[0], ",")
	} else if strings.Contains(rest[0], ",") {
		return fmt.Errorf("a VLAN list needs -m")
	}
	if except {
		if !multi {
			return fmt.Errorf("-e needs -m")
		}
		skip := map[string]bool{}
		for _, id := range ids {
			skip[id] = true
		}
		ids = nil
		for k := range f.table("cfg_vlan") {
			if id := strings.TrimPrefix(k, "VLAN|Vlan"); !skip[id] {
				ids = append(ids, id)
			}
		}
		sort.Strings(ids)
	}
	for _, vid := range ids {
		if err := f.vlanMemberOne(op, vid, port, untagged); err != nil {
			return err
		}
	}
	return nil
}

func (f *FixtureRunner) vlanMemberOne(op, vid, port string, untagged bool) error {
	if _, ok := f.table("cfg_vlan")["VLAN|Vlan"+vid]; !ok {
		return fmt.Errorf("Vlan%s does not exist", vid)
	}
	k := "VLAN_MEMBER|Vlan" + vid + "|" + port
	members := f.table("cfg_vlan_member")
	switch op {
	case "add":
		if !f.hasPort(port) && !strings.HasPrefix(port, "PortChannel") {
			return fmt.Errorf("%s does not exist", port)
		}
		if strings.HasPrefix(port, "PortChannel") {
			if _, ok := f.table("cfg_lag")["PORTCHANNEL|"+port]; !ok {
				return fmt.Errorf("%s does not exist", port)
			}
		}
		if f.lagOf(port) != "" {
			return fmt.Errorf("%s is part of portchannel!", port)
		}
		if f.routerIface(port) {
			return fmt.Errorf("%s is a router interface!", port)
		}
		if f.isMirrorDst(port) {
			return fmt.Errorf("%s is configured as mirror destination port", port)
		}
		if _, ok := members[k]; ok {
			return fmt.Errorf("%s is already a member of Vlan%s", port, vid)
		}
		if untagged {
			for mk, mv := range members {
				if strings.HasSuffix(mk, "|"+port) && mv["tagging_mode"] == "untagged" {
					return fmt.Errorf("%s is already untagged member!", port)
				}
			}
		}
		mode := "tagged"
		if untagged {
			mode = "untagged"
		}
		f.memberJoined(vid, port)
		joined := !f.inAnyVLAN(port)
		if err := f.update("cfg_vlan_member", func(t table) error { t[k] = map[string]string{"tagging_mode": mode}; return nil }); err != nil {
			return err
		}
		if joined {
			f.vlanJoined(port)
		}
		return nil
	case "del":
		if _, ok := members[k]; !ok {
			return fmt.Errorf("%s is not a member of Vlan%s", port, vid)
		}
		if f.staticNames(vid, port) {
			return fmt.Errorf("Batch delete failed: Port %s cannot be removed from Vlan%s. Please remove all associated static Layer 2 multicast group entries first.", port, vid)
		}
		if err := f.update("cfg_vlan_member", func(t table) error { delete(t, k); return nil }); err != nil {
			return err
		}
		if !f.inAnyVLAN(port) {
			f.vlanLeft(port)
		}
		return nil
	}
	return fmt.Errorf("usage")
}

// inAnyVLAN: port is a member of some VLAN.
func (f *FixtureRunner) inAnyVLAN(port string) bool {
	for k := range f.table("cfg_vlan_member") {
		if strings.HasSuffix(k, "|"+port) {
			return true
		}
	}
	return false
}

// routerIface: iface has an address in INTERFACE or PORTCHANNEL_INTERFACE
// (the CLI's is_port_router_interface / is_pc_router_interface).
func (f *FixtureRunner) routerIface(iface string) bool {
	for k := range f.table("cfg_mgmt") {
		if strings.HasPrefix(k, "INTERFACE|"+iface+"|") || strings.HasPrefix(k, "PORTCHANNEL_INTERFACE|"+iface+"|") {
			return true
		}
	}
	return false
}

// shellWords splits a command line the way the shell would for the forms
// the driver writes: plain words and single-quoted strings (sshrun.ShellQuote's
// '\” escape included).
func shellWords(s string) []string {
	var out []string
	var cur strings.Builder
	inWord, inQuote := false, false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch {
		case inQuote:
			if ch == '\'' {
				inQuote = false
			} else {
				cur.WriteByte(ch)
			}
		case ch == '\'':
			inQuote, inWord = true, true
		case ch == '\\' && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
			inWord = true
		case ch == ' ' || ch == '\t':
			if inWord {
				out = append(out, cur.String())
				cur.Reset()
				inWord = false
			}
		default:
			cur.WriteByte(ch)
			inWord = true
		}
	}
	if inWord {
		out = append(out, cur.String())
	}
	return out
}

// vlanDel is `config vlan del [-m]` with the refusals of the 202511 CLI
// (config/vlan.py del_vlan), checked and applied one VLAN at a time as the
// CLI does: snooping on the VLAN (an L2MC row), a VLAN that does not
// exist, an address or a VLAN_INTERFACE row, a member. The VLAN row goes
// with its dhcp_servers.
func (f *FixtureRunner) vlanDel(ids []string) error {
	for _, id := range ids {
		vlan := "Vlan" + id
		if _, ok := f.table("cfg_l2mc")["L2MC|"+vlan]; ok {
			return fmt.Errorf("Vlan%s cannot be removed: IGMP Snooping is enabled (disable first)", id)
		}
		if _, ok := f.table("cfg_vlan")["VLAN|"+vlan]; !ok {
			return fmt.Errorf("%s does not exist", vlan)
		}
		for k := range f.table("cfg_mgmt") {
			if k == "VLAN_INTERFACE|"+vlan || strings.HasPrefix(k, "VLAN_INTERFACE|"+vlan+"|") {
				return fmt.Errorf("%s can not be removed. First remove IP addresses assigned to this VLAN", vlan)
			}
		}
		for k := range f.table("cfg_vlan_member") {
			if strings.HasPrefix(k, "VLAN_MEMBER|"+vlan+"|") {
				return fmt.Errorf("VLAN ID %s can not be removed. First remove all members assigned to this VLAN.", id)
			}
		}
		if err := f.update("cfg_vlan", func(t table) error { delete(t, "VLAN|"+vlan); return nil }); err != nil {
			return err
		}
		if err := f.vlanNetdev(id, false); err != nil {
			return err
		}
		delete(f.stpDefault, id)
	}
	f.writeVLANSTP()
	return nil
}

// resendCounters models counterRepairScript: syncd probes each re-sent
// port alone and polls it with what it can read.
func (f *FixtureRunner) resendCounters(script string) (string, error) {
	var oids []string
	for _, line := range strings.Split(script, "\n") {
		if rest, ok := strings.CutPrefix(line, "OIDS = "); ok {
			if err := json.Unmarshal([]byte(rest), &oids); err != nil {
				return "", fmt.Errorf("counter repair: %w", err)
			}
		}
	}
	if len(oids) == 0 {
		return "", fmt.Errorf("counter repair: no OIDS line")
	}
	f.CounterResends = append(f.CounterResends, oids)
	var out strings.Builder
	for _, oid := range oids {
		out.WriteString("resent " + oid + "\n")
	}
	if f.CountersAfterResend == nil {
		return out.String(), nil
	}
	return out.String(), f.update("counters", func(t table) error {
		for _, oid := range oids {
			m := make(map[string]string, len(f.CountersAfterResend))
			for k, v := range f.CountersAfterResend {
				m[k] = v
			}
			t["COUNTERS:"+oid] = m
		}
		return nil
	})
}
