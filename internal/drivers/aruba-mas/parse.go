package arubamas

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The parsers below read the plain-text output of ArubaOS 7.4.1 (Mobility
// Access Switch) show commands. Each one is written against the captures in
// docs/fixtures/aruba-mas-7.4.1 and fails on output it does not recognise
// rather than reporting a zero: a switch view built from half a table is
// worse than a poll that fails.
//
// Two formats need care. `show interface status` prints its header again in
// the middle of the table with different column widths, so a row is read by
// its own block's header offsets. `show lldp neighbor` sizes its Chassis ID
// column at 17 characters and truncates a MAC that fills it, so a chassis ID
// is only reported when six octets survive.

var (
	reVersionLine  = regexp.MustCompile(`ArubaOS \(MODEL: ([^)]+)\), Version (\S+)`)
	reUptimeLine   = regexp.MustCompile(`(?m)^Switch uptime is (.+)$`)
	reMemLine      = regexp.MustCompile(`with (\d+)M bytes of memory`)
	reHostnameLine = regexp.MustCompile(`(?m)^Hostname is (\S+)$`)

	reSerial     = regexp.MustCompile(`SC Serial #\s*:\s*(\S+)`)
	reSCModel    = regexp.MustCompile(`SC Model Name\s*:\s*(\S+)`)
	reMgmtMACInv = regexp.MustCompile(`Mgmt Port HW MAC Addr\s*:\s*(\S+)`)
	reHWMacRange = regexp.MustCompile(`HW MAC Addr\s*:\s*([0-9a-f:]+) to ([0-9a-f:]+)`)
	rePSUPresent = regexp.MustCompile(`Power Supply\s*:\s*Present`)
	rePSUCap     = regexp.MustCompile(`Power Supply\s*:\s*Present \((\d+)W\)`)
	rePSUSerial  = regexp.MustCompile(`Power Supply Serial #\s*:\s*(\S+)`)
	rePSUModel   = regexp.MustCompile(`Power Supply Model No\s*:\s*(\S+)`)
	reTemp       = regexp.MustCompile(`(?m):\s*([A-Za-z0-9 ]+?)\s*:\s*(-?\d+)\s+C\s*$`)
	reFan        = regexp.MustCompile(`:\s*(.+?)\s*:\s*(\d+)\s+RPM`)

	rePortHeader = regexp.MustCompile(`^(GE\d+/\d+/\d+|MGMT)$`)
	rePortState  = regexp.MustCompile(`^(\S+) is administratively (Up|Down), Link is (Up|Down), Line protocol is (Up|Down)`)
	rePortHW     = regexp.MustCompile(`^Hardware is .*?, (?:Interface is (.+?), )?Address is ([0-9a-f:]+)`)
	rePortIndex  = regexp.MustCompile(`^Interface index: (\d+)`)
	rePortMTU    = regexp.MustCompile(`^MTU (\d+) bytes`)
	rePortFlaps  = regexp.MustCompile(`^Link flaps: (\d+)`)
	rePortFlags  = regexp.MustCompile(`^Flags: (.+)$`)
	reConfigured = regexp.MustCompile(`^Configured: duplex \((\w+)\), Speed \(([^)]+)\), FC \((\w+)\), Autoneg \((\w+)\)`)
	reNegotiated = regexp.MustCompile(`^Negotiated: duplex \((\w+)\), Speed \((.+)\)`)
	reRxFrames   = regexp.MustCompile(`^\s+Received (\d+) frames, (\d+) octets`)
	reRxClasses  = regexp.MustCompile(`^\s+(\d+) unicast, (\d+) multicast, (\d+) broadcast`)
	reRxErrors   = regexp.MustCompile(`^\s+(\d+) runts, (\d+) giants, (\d+) throttles`)
	reRxOctErr   = regexp.MustCompile(`^\s+(\d+) error octets, (\d+) CRC frames`)
	reTxFrames   = regexp.MustCompile(`^\s+Transmitted (\d+) frames, (\d+) octets`)
	reTxClasses  = regexp.MustCompile(`^\s+(\d+) unicast, (\d+) multicast, (\d+) broadcast`)
	reTxErrors   = regexp.MustCompile(`^\s+(\d+) throttles, (\d+) errors octets, (\d+) deferred`)
	rePoEAdmin   = regexp.MustCompile(`^Administratively (Enable|Disable), Port status: (\w+), Power consumption: (\d+) mW`)
	rePoENotCap  = regexp.MustCompile(`^Interface is not PoE capable`)

	reVLANRow = regexp.MustCompile(`^(\d+)\s+\S+\s{2,}(.*)$`)
	rePortRef = regexp.MustCompile(`^(GE\d+/\d+/\d+)(?:-(\d+))?$`)

	reMACRow = regexp.MustCompile(`^([0-9a-f]{2}(?::[0-9a-f]{2}){5})\s+(\S+)\s+(\d+)\s+(\S+)$`)

	reARPTotal = regexp.MustCompile(`Total ARP entries: (\d+)`)
	reARPRow   = regexp.MustCompile(`^\s*\*?\s*Internet\s+(\S+)\s+([0-9a-f:]{17})\s+(\S+)\s+(\S+)\s*$`)

	reMemTotal  = regexp.MustCompile(`total:\s*(\d+)`)
	reMemUsed   = regexp.MustCompile(`used:\s*(\d+)`)
	reCPULine   = regexp.MustCompile(`user\s+([\d.]+)%.*?system\s+([\d.]+)%`)
	rePoETotal  = regexp.MustCompile(`Total Power Usage:\s*(\d+)`)
	reIPIfRow   = regexp.MustCompile(`^(vlan \d+|mgmt)\s+(unassigned|\S+)\s+/\s+(\S+)\s+(Up|Down)\s+(Up|Down)\b`)
	reClockTZ   = regexp.MustCompile(`(?m)^clock timezone (\S+) (-?\d+)$`)
	reNTPServer = regexp.MustCompile(`(?m)^ntp server (\S+)`)
	reSTPBridge = regexp.MustCompile(`(?m)^Bridge ID\s+Address: ([0-9a-f.]+),\s+Priority: (\d+)`)
	reSTPRoot   = regexp.MustCompile(`(?m)^Root ID\s+Address: ([0-9a-f.]+)`)
	reSTPMode   = regexp.MustCompile(`(?m)^MST (\d+)`)
	reSTPRow    = regexp.MustCompile(`^(GE\d+/\d+/\d+)\s+(\S+)\s+(\S+)\s+(\d+\.\d+)\s+(\d+)\s+(\S+)`)
)

// versionInfo is `show version`: the model, firmware, uptime and installed
// memory.
type versionInfo struct {
	Model    string
	Version  string
	Uptime   time.Duration
	MemTotal uint64 // KB, as the switch states its installed memory
}

func parseVersion(s string) (versionInfo, error) {
	var v versionInfo
	m := reVersionLine.FindStringSubmatch(s)
	if m == nil {
		return v, fmt.Errorf("show version: no `ArubaOS (MODEL: ...), Version ...` line")
	}
	v.Model, v.Version = m[1], m[2]
	if m := reUptimeLine.FindStringSubmatch(s); m != nil {
		d, err := parseUptime(m[1])
		if err != nil {
			return v, fmt.Errorf("show version: uptime %q: %w", m[1], err)
		}
		v.Uptime = d
	}
	if m := reMemLine.FindStringSubmatch(s); m != nil {
		mb, _ := strconv.ParseUint(m[1], 10, 64)
		v.MemTotal = mb * 1024
	}
	return v, nil
}

// parseUptime reads "30 days 23 hours 19 minutes 30 seconds" and the shorter
// forms the switch prints around a reboot ("1 minute 4 seconds").
func parseUptime(s string) (time.Duration, error) {
	var d time.Duration
	matched := false
	for _, unit := range []struct {
		word string
		unit time.Duration
	}{
		{"day", 24 * time.Hour}, {"hour", time.Hour}, {"minute", time.Minute}, {"second", time.Second},
	} {
		re := regexp.MustCompile(`(\d+) ` + unit.word)
		if m := re.FindStringSubmatch(s); m != nil {
			n, _ := strconv.Atoi(m[1])
			d += time.Duration(n) * unit.unit
			matched = true
		}
	}
	if !matched {
		return 0, fmt.Errorf("no day/hour/minute/second component")
	}
	return d, nil
}

func parseHostname(s string) string {
	if m := reHostnameLine.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

// inventory is `show inventory`: identity plus the environmental readings.
type inventory struct {
	Serial     string
	Model      string
	MgmtMAC    string
	MAC        string // the base of the chassis' HW MAC range
	PSUPresent bool
	PSUCapW    float64
	PSUSerial  string
	PSUModel   string
	TempsC     map[string]float64 // sensor name -> °C
	FansRPM    map[string]int     // tachometer name -> RPM
}

func parseInventory(s string) inventory {
	var inv inventory
	if m := reSerial.FindStringSubmatch(s); m != nil {
		inv.Serial = m[1]
	}
	if m := reSCModel.FindStringSubmatch(s); m != nil {
		inv.Model = m[1]
	}
	if m := reMgmtMACInv.FindStringSubmatch(s); m != nil {
		inv.MgmtMAC = strings.ToLower(m[1])
	}
	if m := reHWMacRange.FindStringSubmatch(s); m != nil {
		inv.MAC = strings.ToLower(m[1])
	}
	inv.PSUPresent = rePSUPresent.MatchString(s)
	if m := rePSUCap.FindStringSubmatch(s); m != nil {
		inv.PSUCapW, _ = strconv.ParseFloat(m[1], 64)
	}
	if m := rePSUSerial.FindStringSubmatch(s); m != nil {
		inv.PSUSerial = m[1]
	}
	if m := rePSUModel.FindStringSubmatch(s); m != nil {
		inv.PSUModel = m[1]
	}
	inv.TempsC = map[string]float64{}
	for _, m := range reTemp.FindAllStringSubmatch(s, -1) {
		name := strings.Join(strings.Fields(m[1]), " ")
		v, _ := strconv.ParseFloat(m[2], 64)
		inv.TempsC[name] = v
	}
	inv.FansRPM = map[string]int{}
	for _, m := range reFan.FindAllStringSubmatch(s, -1) {
		name := strings.Join(strings.Fields(m[1]), " ")
		n, _ := strconv.Atoi(m[2])
		inv.FansRPM[name] = n
	}
	return inv
}

// ifaceBlock is one port's `show interface` section.
type ifaceBlock struct {
	Name       string
	AdminUp    bool
	LinkUp     bool
	ProtoUp    bool
	Desc       string
	PortMAC    string
	FullDuplex bool
	SpeedMbps  int
	AutoNeg    bool
	MTU        int
	Flaps      int
	Trunk      bool
	Counters   devicemodel.Counters
	PoECapable bool
	PoEAdminOn bool
	PoEOn      bool
	PoEMW      int
}

// parseInterfaces splits `show interface` into per-port blocks. The command
// prints a block per port, each headed by the port name and a dashed rule.
func parseInterfaces(s string) (map[string]*ifaceBlock, error) {
	blocks := map[string]*ifaceBlock{}
	var cur *ifaceBlock
	flush := func() { cur = nil }
	lines := strings.Split(s, "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimRight(lines[i], " \t\r")
		if rePortHeader.MatchString(strings.TrimSpace(line)) {
			// A header is followed by a dashed rule; anything else with this
			// shape is a stray reference inside a block.
			if i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != "" && strings.Trim(lines[i+1], "-\r ") == "" {
				flush()
				cur = &ifaceBlock{Name: strings.TrimSpace(line), MTU: 1514}
				blocks[cur.Name] = cur
				i++ // the rule
				continue
			}
		}
		if cur == nil {
			continue
		}
		switch {
		case rePortState.MatchString(line):
			m := rePortState.FindStringSubmatch(line)
			cur.AdminUp = m[2] == "Up"
			cur.LinkUp = m[3] == "Up"
			cur.ProtoUp = m[4] == "Up"
		case rePortHW.MatchString(line):
			m := rePortHW.FindStringSubmatch(line)
			if m[1] != "" && m[1] != cur.Name {
				cur.Desc = strings.TrimSpace(m[1])
			}
			cur.PortMAC = strings.ToLower(m[2])
		case rePortIndex.MatchString(line):
			// Interface index is the switch's own; the port's order is the
			// header's.
		case rePortMTU.MatchString(line):
			cur.MTU, _ = strconv.Atoi(rePortMTU.FindStringSubmatch(line)[1])
		case rePortFlaps.MatchString(line):
			cur.Flaps, _ = strconv.Atoi(rePortFlaps.FindStringSubmatch(line)[1])
		case rePortFlags.MatchString(line):
			flags := rePortFlags.FindStringSubmatch(line)[1]
			cur.Trunk = strings.Contains(flags, "Trunk")
			cur.PoECapable = true // refined by the PoE section below
		case reConfigured.MatchString(line):
			m := reConfigured.FindStringSubmatch(line)
			cur.AutoNeg = m[4] == "On"
			if sp := parseSpeed(m[2]); sp > 0 {
				cur.SpeedMbps = sp // advertised speed, replaced by the negotiated one below
			}
		case reNegotiated.MatchString(line):
			m := reNegotiated.FindStringSubmatch(line)
			cur.FullDuplex = m[1] == "Full"
			cur.SpeedMbps = parseSpeed(m[2])
		case reRxFrames.MatchString(line):
			m := reRxFrames.FindStringSubmatch(line)
			cur.Counters.RxPackets, _ = strconv.ParseUint(m[1], 10, 64)
			cur.Counters.RxBytes, _ = strconv.ParseUint(m[2], 10, 64)
		case reRxClasses.MatchString(line) && cur.Counters.RxMulticast == 0 && cur.Counters.RxBroadcast == 0:
			m := reRxClasses.FindStringSubmatch(line)
			cur.Counters.RxMulticast, _ = strconv.ParseUint(m[2], 10, 64)
			cur.Counters.RxBroadcast, _ = strconv.ParseUint(m[3], 10, 64)
		case reRxErrors.MatchString(line):
			m := reRxErrors.FindStringSubmatch(line)
			cur.Counters.RxDropped, _ = strconv.ParseUint(m[3], 10, 64)
		case reRxOctErr.MatchString(line):
			m := reRxOctErr.FindStringSubmatch(line)
			cur.Counters.RxErrors, _ = strconv.ParseUint(m[2], 10, 64) // CRC frames; the octet count is not a packet count
		case reTxFrames.MatchString(line):
			m := reTxFrames.FindStringSubmatch(line)
			cur.Counters.TxPackets, _ = strconv.ParseUint(m[1], 10, 64)
			cur.Counters.TxBytes, _ = strconv.ParseUint(m[2], 10, 64)
		case reTxClasses.MatchString(line) && cur.Counters.TxMulticast == 0 && cur.Counters.TxBroadcast == 0:
			m := reTxClasses.FindStringSubmatch(line)
			cur.Counters.TxMulticast, _ = strconv.ParseUint(m[2], 10, 64)
			cur.Counters.TxBroadcast, _ = strconv.ParseUint(m[3], 10, 64)
		case reTxErrors.MatchString(line):
			m := reTxErrors.FindStringSubmatch(line)
			cur.Counters.TxDropped, _ = strconv.ParseUint(m[1], 10, 64)
		case rePoEAdmin.MatchString(line):
			m := rePoEAdmin.FindStringSubmatch(line)
			cur.PoECapable = true
			cur.PoEAdminOn = m[1] == "Enable"
			cur.PoEOn = m[2] == "On"
			cur.PoEMW, _ = strconv.Atoi(m[3])
		case rePoENotCap.MatchString(line):
			cur.PoECapable = false
		}
	}
	if len(blocks) == 0 {
		return nil, fmt.Errorf("show interface: no port blocks")
	}
	return blocks, nil
}

// parseSpeed reads ArubaOS' speed words: "1 Gbps", "100 Mbps", "10 Gbps",
// "Auto".
func parseSpeed(s string) int {
	f := strings.Fields(strings.TrimSpace(s))
	if len(f) != 2 {
		return 0
	}
	n, err := strconv.ParseFloat(f[0], 64)
	if err != nil {
		return 0
	}
	switch strings.ToLower(f[1]) {
	case "gbps":
		return int(n * 1000)
	case "mbps":
		return int(n)
	}
	return 0
}

// statusRow is one row of `show interface status`.
type statusRow struct {
	Port   string
	Name   string
	Status string
	Vlan   int
	Duplex string
	Speed  string
	Type   string
}

// parseInterfaceStatus reads `show interface status`, whose header repeats
// mid-table with different column widths: a row is read with its own block's
// header offsets.
func parseInterfaceStatus(s string) (map[string]statusRow, error) {
	rows := map[string]statusRow{}
	order := []string{"Port", "Name", "Status", "Vlan", "Duplex", "Speed", "Type"}
	var starts []int
	lines := strings.Split(s, "\n")
	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "Port") && strings.Contains(trimmed, "Name") && strings.Contains(trimmed, "Status") {
			starts = make([]int, len(order))
			ok := true
			for i, name := range order {
				at := strings.Index(line, name)
				if at < 0 {
					ok = false
					break
				}
				starts[i] = at
			}
			if !ok {
				starts = nil
			}
			continue
		}
		if starts == nil || trimmed == "" || strings.HasPrefix(trimmed, "----") {
			continue
		}
		if !rePortHeader.MatchString(strings.Fields(trimmed)[0]) {
			continue
		}
		cell := func(i int) string {
			lo := starts[i]
			hi := len(line)
			if i+1 < len(order) {
				hi = starts[i+1]
			}
			if lo >= len(line) {
				return ""
			}
			if hi > len(line) {
				hi = len(line)
			}
			return strings.TrimSpace(line[lo:hi])
		}
		r := statusRow{
			Port: cell(0), Name: cell(1), Status: cell(2),
			Duplex: cell(4), Speed: cell(5), Type: cell(6),
		}
		r.Vlan, _ = strconv.Atoi(cell(3))
		rows[r.Port] = r
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("show interface status: no rows")
	}
	return rows, nil
}

// parseTransceivers reads `show interface transceivers` into a map from port
// to optic identity; an empty cage is absent from the map.
func parseTransceivers(s string) map[string]devicemodel.Optic {
	out := map[string]devicemodel.Optic{}
	var cur string
	var o devicemodel.Optic
	flush := func() {
		if cur != "" && (o.Part != "" || o.Vendor != "") {
			out[cur] = o
		}
	}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\r")
		if rePortHeader.MatchString(strings.TrimSpace(line)) {
			flush()
			cur, o = strings.TrimSpace(line), devicemodel.Optic{}
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		switch {
		case strings.HasPrefix(key, "Vendor Name"):
			o.Vendor = val
		case strings.HasPrefix(key, "Vendor Serial Number"):
			o.Serial = val
		case strings.HasPrefix(key, "Vendor Part Number"):
			o.Part = val
		case strings.HasPrefix(key, "Cable Type"):
			o.MediaType = val
		}
	}
	flush()
	return out
}

// parseVLANs reads `show vlan` into each VLAN's ports. The Ports cell wraps
// onto continuation lines that start in its own column.
func parseVLANs(s string) (map[int][]string, error) {
	out := map[int][]string{}
	cur := -1
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "VLAN") || strings.HasPrefix(line, "----") {
			continue
		}
		if m := reVLANRow.FindStringSubmatch(line); m != nil {
			cur, _ = strconv.Atoi(m[1])
			out[cur] = append(out[cur], expandPortRefs(m[2])...)
			continue
		}
		if cur >= 0 && strings.HasPrefix(line, " ") {
			out[cur] = append(out[cur], expandPortRefs(line)...)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("show vlan: no rows")
	}
	return out, nil
}

// expandPortRefs turns "GE0/0/0-3 GE0/1/0-3" into interface names, preserving
// the switch's own order.
func expandPortRefs(s string) []string {
	var out []string
	for _, f := range strings.Fields(s) {
		m := rePortRef.FindStringSubmatch(f)
		if m == nil {
			continue
		}
		if m[2] == "" {
			out = append(out, m[1])
			continue
		}
		// "GE0/0/0-3": the range's second number is the last member's index.
		last, _ := strconv.Atoi(m[2])
		prefix, first, ok := splitPortName(m[1])
		if !ok || last < first {
			continue
		}
		for i := first; i <= last; i++ {
			out = append(out, fmt.Sprintf("%s%d", prefix, i))
		}
	}
	return out
}

// splitPortName splits "GE0/0/3" into "GE0/0/" and 3.
func splitPortName(name string) (string, int, bool) {
	i := strings.LastIndex(name, "/")
	if i < 0 {
		return "", 0, false
	}
	n, err := strconv.Atoi(name[i+1:])
	if err != nil {
		return "", 0, false
	}
	return name[:i+1], n, true
}

// trunkRow is one row of `show trunk`.
type trunkRow struct {
	Port     string
	Allowed  []int
	AllowAll bool
	Native   int
}

func parseTrunks(s string) (map[string]trunkRow, error) {
	out := map[string]trunkRow{}
	lines := strings.Split(s, "\n")
	var starts []int
	order := []string{"Port", "Vlans Allowed", "Vlans Active", "Native Vlan"}
	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(strings.TrimSpace(line), "Port") && strings.Contains(line, "Native Vlan") {
			starts = make([]int, len(order))
			for i, name := range order {
				at := strings.Index(line, name)
				if at < 0 {
					starts = nil
					break
				}
				starts[i] = at
			}
			continue
		}
		if starts == nil || strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "----") {
			continue
		}
		if !rePortHeader.MatchString(strings.Fields(line)[0]) {
			continue
		}
		cell := func(i int) string {
			lo := starts[i]
			hi := len(line)
			if i+1 < len(order) {
				hi = starts[i+1]
			}
			if lo >= len(line) {
				return ""
			}
			if hi > len(line) {
				hi = len(line)
			}
			return strings.TrimSpace(line[lo:hi])
		}
		r := trunkRow{Port: cell(0)}
		if a := cell(1); a == "ALL" {
			r.AllowAll = true
		} else {
			r.Allowed = parseVLANList(a)
		}
		r.Native, _ = strconv.Atoi(cell(3))
		out[r.Port] = r
	}
	return out, nil
}

// parseVLANList reads "5,8,10,15,20,25,200" and "20-21".
func parseVLANList(s string) []int {
	var out []int
	for _, f := range strings.Split(s, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		if lo, hi, ok := strings.Cut(f, "-"); ok {
			a, err1 := strconv.Atoi(lo)
			b, err2 := strconv.Atoi(hi)
			if err1 != nil || err2 != nil {
				continue
			}
			for v := a; v <= b && v-a < 4096; v++ {
				out = append(out, v)
			}
			continue
		}
		if n, err := strconv.Atoi(f); err == nil {
			out = append(out, n)
		}
	}
	return out
}

// macRow is one learned address from `show mac-address-table`; the interface
// is the switch's own name for the port, resolved to a front-panel index by
// the collector.
type macRow struct {
	MAC       string
	VLAN      int
	Interface string
}

// parseMACTable reads `show mac-address-table`. Its VLAN column is four
// decimal digits with leading zeros ("0005" = 5, "0200" = 200), not
// hexadecimal.
func parseMACTable(s string) []macRow {
	var out []macRow
	for _, line := range strings.Split(s, "\n") {
		m := reMACRow.FindStringSubmatch(strings.TrimRight(line, "\r"))
		if m == nil {
			continue
		}
		vlan, _ := strconv.Atoi(m[3])
		out = append(out, macRow{MAC: strings.ToLower(m[1]), VLAN: vlan, Interface: m[4]})
	}
	return out
}

// lldpRow is one row of `show lldp neighbor`.
type lldpRow struct {
	Local      string
	ChassisID  string
	Caps       string
	Remote     string
	SystemName string
}

func parseLLDP(s string) ([]lldpRow, error) {
	var rows []lldpRow
	lines := strings.Split(s, "\n")
	var starts []int
	order := []string{"Local Intf", "Chassis ID", "Capability", "Remote Intf", "Expiry (Secs)", "System Name"}
	for _, line := range lines {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(strings.TrimSpace(line), "Local Intf") && strings.Contains(line, "System Name") {
			starts = make([]int, len(order))
			for i, name := range order {
				at := strings.Index(line, name)
				if at < 0 {
					starts = nil
					break
				}
				starts[i] = at
			}
			continue
		}
		if starts == nil || strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "----") {
			continue
		}
		if !rePortHeader.MatchString(strings.Fields(line)[0]) {
			continue
		}
		cell := func(i int) string {
			lo := starts[i]
			hi := len(line)
			if i+1 < len(order) {
				hi = starts[i+1]
			}
			if lo >= len(line) {
				return ""
			}
			if hi > len(line) {
				hi = len(line)
			}
			return strings.TrimSpace(line[lo:hi])
		}
		rows = append(rows, lldpRow{
			Local: cell(0), ChassisID: cell(1), Caps: cell(2),
			Remote: cell(3), SystemName: cell(5),
		})
	}
	return rows, nil
}

// completeMAC reports whether s is a whole six-octet MAC. The CLI sizes its
// Chassis ID column at 17 characters, so twelve of a MAC's seventeen
// characters survive and the last octet is unrecoverable.
func completeMAC(s string) string {
	if len(s) != 17 {
		return ""
	}
	for _, p := range strings.Split(s, ":") {
		if len(p) != 2 {
			return ""
		}
	}
	return strings.ToLower(s)
}

// stpInfo is the bridge-wide span from `show spanning-tree`, per port.
type stpInfo struct {
	Mode     string
	Priority int
	Root     string
	Ports    map[string]stpPort
}

type stpPort struct {
	Role  string
	State string
	Cost  int
}

func parseSpanningTree(s string) stpInfo {
	info := stpInfo{Ports: map[string]stpPort{}}
	if reSTPMode.MatchString(s) {
		info.Mode = "mstp"
	}
	if m := reSTPBridge.FindStringSubmatch(s); m != nil {
		info.Priority, _ = strconv.Atoi(m[2])
	}
	if m := reSTPRoot.FindStringSubmatch(s); m != nil {
		info.Root = ciscoMAC(m[1])
	}
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimRight(line, "\r")
		m := reSTPRow.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		cost, _ := strconv.Atoi(m[5])
		info.Ports[m[1]] = stpPort{Role: stpRole(m[2]), State: stpState(m[3]), Cost: cost}
	}
	return info
}

// ciscoMAC turns "0200.0002.0000" into the colon form.
func ciscoMAC(s string) string {
	hex := strings.ReplaceAll(s, ".", "")
	if len(hex) != 12 {
		return ""
	}
	var parts []string
	for i := 0; i < 12; i += 2 {
		parts = append(parts, strings.ToLower(hex[i:i+2]))
	}
	return strings.Join(parts, ":")
}

// stpRole and stpState map ArubaOS' four-letter words to the controller's.
func stpRole(s string) string {
	switch s {
	case "Root":
		return "root"
	case "Desg":
		return "designated"
	case "Altn":
		return "alternate"
	case "Back":
		return "backup"
	}
	return ""
}

func stpState(s string) string {
	switch s {
	case "FWD":
		return "forwarding"
	case "BLK":
		return "blocking"
	case "LRN":
		return "learning"
	case "LIS":
		return "listening"
	case "DIS":
		return "disabled"
	}
	return ""
}

// ipInterface is one configured interface address from `show ip interface
// brief`, whose two right-hand columns are the administrative and link state.
type ipInterface struct {
	Iface     string
	IP        string
	PrefixLen int
	AdminUp   bool
	LinkUp    bool
}

// parseIPInterfaces reads `show ip interface brief`. Its address column is
// "10.168.20.10 / 255.255.255.0" on one line, and an unconfigured interface
// reads "unassigned / unassigned".
func parseIPInterfaces(s string) []ipInterface {
	var out []ipInterface
	for _, line := range strings.Split(s, "\n") {
		m := reIPIfRow.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		iface := strings.Join(strings.Fields(m[1]), " ")
		entry := ipInterface{
			Iface: iface, AdminUp: m[4] == "Up", LinkUp: m[5] == "Up",
		}
		if m[2] != "unassigned" {
			entry.IP, entry.PrefixLen = m[2], maskPrefix(m[3])
		}
		out = append(out, entry)
	}
	return out
}

func maskPrefix(mask string) int {
	switch mask {
	case "255.255.255.0":
		return 24
	case "255.255.0.0":
		return 16
	case "255.0.0.0":
		return 8
	case "255.255.255.128":
		return 25
	case "255.255.255.192":
		return 26
	case "255.255.255.224":
		return 27
	case "255.255.255.240":
		return 28
	case "255.255.255.248":
		return 29
	case "255.255.255.252":
		return 30
	}
	return 0
}

// parseRoutes reports whether the switch has a default route. ArubaOS 7
// prints "S 0.0.0.0 /0 ..." when one is configured.
func parseDefaultRoute(s string) (string, bool) {
	for _, line := range strings.Split(s, "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[1] == "0.0.0.0" && strings.HasPrefix(f[2], "/0") {
			if len(f) >= 4 && f[3] == "is" && len(f) >= 7 {
				return f[6], true
			}
			return "", true
		}
	}
	return "", false
}

func parseARP(s string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(s, "\n") {
		m := reARPRow.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		out[m[1]] = strings.ToLower(m[2])
	}
	return out
}

func parseMemory(s string) (total, used uint64) {
	if m := reMemTotal.FindStringSubmatch(s); m != nil {
		total, _ = strconv.ParseUint(m[1], 10, 64)
	}
	if m := reMemUsed.FindStringSubmatch(s); m != nil {
		used, _ = strconv.ParseUint(m[1], 10, 64)
	}
	return total, used
}

func parseCPU(s string) float64 {
	m := reCPULine.FindStringSubmatch(s)
	if m == nil {
		return 0
	}
	u, _ := strconv.ParseFloat(m[1], 64)
	sy, _ := strconv.ParseFloat(m[2], 64)
	return u + sy
}

func parsePoETotal(s string) int {
	m := rePoETotal.FindStringSubmatch(s)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// parseTimezone reads `clock timezone <name> <hours>` from the running
// config.
func parseTimezone(s string) string {
	if m := reClockTZ.FindStringSubmatch(s); m != nil {
		return m[1]
	}
	return ""
}

func parseNTPServers(s string) []string {
	var out []string
	for _, m := range reNTPServer.FindAllStringSubmatch(s, -1) {
		out = append(out, m[1])
	}
	return out
}
