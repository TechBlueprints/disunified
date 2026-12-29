package sonic

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// Spanning tree and loop protection where the image has no STP daemon
// (docs/drivers/sonic.md §11.5): disunified-l2d (l2d.py) on the switch runs
// mstpd on the kernel bridge and mirrors its port states into the stock
// orchagent's StpOrch; this file installs it, writes its config from the
// controller's push and reads its view back. An image with FEATURE|stp
// (community stpd, PVST) keeps the `config spanning-tree` path instead.

var (
	//go:embed l2d.py
	l2dScript string
	//go:embed bridge-stp.sh
	bridgeSTPScript string
	//go:embed disunified-l2d.service
	l2dUnit string
	//go:embed build-mstpd.sh
	buildMstpdScript string
	//go:embed build-hostapd.sh
	buildHostapdScript string
	//go:embed leave-pre-check.sh
	leavePreCheckScript string
	//go:embed disunified-leave.service
	leaveUnit string
)

// Where the pieces live on the switch. /etc/sonic survives an image
// upgrade (the config); the rest lives in the image's overlay and is
// installed again after one.
const (
	l2dPath     = "/usr/local/sbin/disunified-l2d"
	bridgeSTP   = "/usr/sbin/bridge-stp" // the kernel calls /sbin/bridge-stp; /sbin is usr/sbin on Debian 12
	l2dUnitPath = "/etc/systemd/system/disunified-l2d.service"
	// Leaving before a planned stop (docs/drivers/sonic.md §11.47): the
	// unit whose stop runs `disunified-l2d --leave`, and the marker line
	// that makes a platform's platform_reboot_pre_check ours to replace.
	leaveUnitPath = "/etc/systemd/system/disunified-leave.service"
	leaveMarker   = "\n# disunified-leave:"
	l2ConfPath    = "/etc/sonic/disunified/l2.json"
	mstpdBuildIn  = "/var/lib/disunified/mstpd-build"
	// The 802.1X authenticator (§11.26): hostapd built on the switch as
	// mstpd is, and the RADIUS secrets l2d hands it -- root's alone, never
	// in l2.json (which collect.py reads as the login user).
	hostapdBuildIn  = "/var/lib/disunified/hostapd-build"
	dot1xSecretPath = "/etc/sonic/disunified/dot1x-radius"
	// l2dConfTaken is the sha256 of the l2.json the running l2d last
	// finished a pass with (l2d.py CONF_TAKEN, tmpfs, readable by all;
	// §11.26.17).
	l2dConfTaken = "/run/disunified-l2d/conf"

	l2Command           = "bash -s -- disunified-l2"
	mstpdBuildCommand   = "bash -s -- disunified-mstpd-build"
	hostapdBuildCommand = "bash -s -- disunified-hostapd-build"
	// l2DeadmanCancel runs over a fresh connection once STP is up and the
	// switch still answers.
	l2DeadmanCancel = "sudo systemctl stop disunified-l2d-deadman.timer"
	l2CheckCommand  = "sonic-db-cli STATE_DB HGET 'DUI_STP_TABLE|Bridge' mstpd"
	// l2DeadmanAfter is how long a first enable may leave the switch
	// unreachable before the switch undoes it by itself.
	l2DeadmanAfter = 180 * time.Second
)

// Loop protection as Ubiquiti's own SONiC switches run it
// (MAC_MOVE_GUARD|GLOBAL on the ECS Aggregation, §9).
const (
	loopThreshold = 10  // MAC moves
	loopInterval  = 5   // within this many seconds
	loopHold      = 150 // seconds the port stays down
)

// DHCP rate detection (docs/drivers/sonic.md §11.17): UniFi's alert is
// "Incoming DHCP packets exceed 300/sec" on a port, a fixed figure no push
// carries. l2d counts each port's DHCP requests against it; dhcpRateCoPP is
// the CPU rate of the DHCP trap's own CoPP group while it does, above what
// one port at the threshold sends.
const (
	dhcpRateThreshold = 300 // requests per second on one port
	dhcpRateCoPP      = 600 // packets per second, the whole switch
)

// l2Conf is l2d's config file (l2d.py load_conf).
type l2Conf struct {
	STP       l2STP   `json:"stp"`
	LoopGuard l2Guard `json:"loop_guard"`
	// DHCPRate is the DHCP rate detector, on wherever l2d runs: the limit
	// is the switch's own, not a controller setting.
	DHCPRate l2DHCPRate `json:"dhcp_rate"`
	// MacLock is the MAC Address Filter's watch: each secured bridge port
	// (an interface, or the PortChannel it is a member of) with its allowed
	// MACs, lower case and sorted (an empty list allows nothing, as on a
	// UniFi switch). nil when no port is secured, so a config written before
	// it existed reads the same.
	MacLock *l2MacLock `json:"mac_lock,omitempty"`
	// Dot1X is 802.1X port authentication: each controlled interface with
	// its mode (a force_authorized one is listed and left open), the
	// RADIUS servers (their secrets are in dot1xSecretPath, one per line,
	// in this order) and the switch's own address as the NAS. nil when no
	// port is controlled.
	Dot1X *l2Dot1X `json:"dot1x,omitempty"`
	// Deadman is set by the switch when the dead-man timer undid a first
	// enable: the time it fired. The driver does not enable STP again until
	// the controller has turned it off and on.
	Deadman string `json:"deadman,omitempty"`
}

type l2STP struct {
	Enabled  bool              `json:"enabled"`
	Version  string            `json:"version"`
	Priority int               `json:"priority"`
	Ports    map[string]l2Port `json:"ports,omitempty"`
}

type l2Port struct {
	Enabled   bool   `json:"enabled"`
	Edge      string `json:"edge"`
	BPDUGuard bool   `json:"bpdu_guard"`
}

type l2Guard struct {
	Enabled   bool     `json:"enabled"`
	Threshold int      `json:"threshold"`
	Interval  int      `json:"interval"`
	Hold      int      `json:"hold"`
	Ports     []string `json:"ports,omitempty"`
}

type l2DHCPRate struct {
	Enabled   bool `json:"enabled"`
	Threshold int  `json:"threshold"`
	Rate      int  `json:"rate"`
}

type l2MacLock struct {
	Ports map[string][]string `json:"ports"`
}

type l2Dot1X struct {
	Servers []l2RADIUS        `json:"servers"`
	NASIP   string            `json:"nas_ip,omitempty"`
	Ports   map[string]string `json:"ports"`
	// IdleTimeout is each mac_based interface's idle timeout in seconds
	// (the push's dot1x.idle_timeout): a host admitted by its MAC address
	// and silent that long must authenticate again (§11.26.8).
	IdleTimeout map[string]int `json:"idle_timeout,omitempty"`
	// HoldVLAN, AnchorVLAN and VLANs: 802.1X's reserved VLANs and, for
	// each interface CONFIG_DB holds in the hold VLAN, the VLANs the
	// controller gives it (§11.26.15); l2d moves an admitted port into them
	// at run time. Absent (0, nil) with options.dot1x_hold_vlan off: l2d
	// then moves nothing, as before 2026-12-01. NativeVLAN is the stand-in
	// for UniFi's VLAN 1 (a RADIUS-assigned VLAN 1 is it), DynVLAN the
	// push's switch.dot1x.dynvlan (a VLAN in an Access-Accept places the
	// host, §11.26.16).
	HoldVLAN   int                  `json:"hold_vlan,omitempty"`
	AnchorVLAN int                  `json:"anchor_vlan,omitempty"`
	NativeVLAN int                  `json:"native_vlan,omitempty"`
	DynVLAN    bool                 `json:"dynvlan,omitempty"`
	VLANs      map[string]heldVLANs `json:"vlans,omitempty"`
}

// eapPorts: a port takes 802.1X hosts (every authenticating mode does; a
// MAC Address port too, beside its MAC-authenticated ones).
func (d *l2Dot1X) eapPorts() bool { return d.authenticates() }

// authenticates: a port runs an authenticator (a force-authorised or
// force-unauthorised one needs none, so hostapd is built only for these).
func (d *l2Dot1X) authenticates() bool {
	if d == nil {
		return false
	}
	for _, m := range d.Ports {
		switch devicemodel.Dot1XMode(m) {
		case devicemodel.Dot1XAuto, devicemodel.Dot1XMultiHost, devicemodel.Dot1XMACBased:
			return true
		}
	}
	return false
}

type l2RADIUS struct {
	IP   string `json:"ip"`
	Port int    `json:"port"`
}

// l2Inst is collect.py's l2d section: what is installed and running.
type l2Inst struct {
	Files map[string]string `json:"files"` // path -> sha256, "" = absent
	Mstpd string            `json:"mstpd"` // `mstpd -V`, "" = not installed
	// Hostapd is `hostapd -v`'s first line ("" = not installed); nil in a
	// capture from before 802.1X (§11.26), which claims nothing for it.
	Hostapd      *string `json:"hostapd"`
	HostapdBuild string  `json:"hostapd_build"` // as Build, for hostapd
	// HostapdVLAN: the installed hostapd reads a RADIUS-assigned VLAN (the
	// build's marker, hostapdVLANMarker; §11.26.16); nil in a capture from
	// before 2026-12-01.
	HostapdVLAN *bool `json:"hostapd_vlan"`
	// Dot1XSecret: the RADIUS secrets file exists (dot1xSecretPath; never
	// read); nil in a capture from before 2026-11-15.
	Dot1XSecret *bool   `json:"dot1x_secret"`
	Service     string  `json:"service"`
	Deadman     string  `json:"deadman"`
	Build       string  `json:"build"` // "running", "ok", "failed: …", ""
	Docker      bool    `json:"docker"`
	STPState    string  `json:"stp_state"`
	Conf        *l2Conf `json:"conf"`
	// Hold is the VLAN hold (§11.45); nil in a capture from before it.
	Hold *l2Hold `json:"hold"`
	// Leave is the stop hooks (§11.47); nil in a capture from before them.
	Leave   *l2Leave `json:"leave"`
	present bool     // the section was in the capture
}

// l2Leave is what collect.py reads of the hooks that take the ports down
// before a planned stop (docs/drivers/sonic.md §11.47): the platform's
// reboot pre-check (its path, "" when the platform directory is not
// there; its sha256, "" when absent; whether it carries leaveMarker), the
// leave unit's state, and l2d's leave marker, if one is there.
type l2Leave struct {
	PreCheck     string     `json:"pre_check"`
	PreCheckSHA  string     `json:"pre_check_sha"`
	PreCheckOurs bool       `json:"pre_check_ours"`
	Unit         string     `json:"unit"`
	Swss         string     `json:"swss"`
	Syncd        string     `json:"syncd"`
	Mark         *leaveMark `json:"mark"`
}

type leaveMark struct {
	Time float64 `json:"time"`
	Why  string  `json:"why"`
}

// l2Hold is CONFIG_DB STP_EXTERNAL|GLOBAL's hold, running and saved, and the
// holding instance orchagent publishes (STATE_DB STP_TABLE|GLOBAL
// hold_instance): only an image with the kit's sonic-swss 0006 does, and only
// while the hold is on. On an image without the patch the row is inert.
type l2Hold struct {
	Running  string `json:"running"`
	Saved    string `json:"saved"`
	Instance string `json:"instance"`
}

func (h *l2Hold) present() bool { return h != nil && (h.Running == "enabled" || h.Saved == "enabled") }
func (h *l2Hold) complete() bool {
	return h != nil && h.Running == "enabled" && h.Saved == "enabled"
}

// The VLAN hold (docs/drivers/sonic.md §11.45). While disunified-l2d runs
// spanning tree, CONFIG_DB says so, and an image with sonic-swss 0006 creates
// every VLAN in an STP instance where no port forwards until l2d maps it, and
// returns an unmapped VLAN there rather than to the default instance, where
// every port forwards. It is in the saved config, so orchagent has it before
// its first VLAN at a boot. It goes (running and saved) before l2d lets the
// VLANs go when spanning tree goes off, or they would stay held with nothing
// to place them: orchagent moves every held VLAN to the default instance
// when the row goes.
const (
	holdSet    = "sudo sonic-db-cli CONFIG_DB HSET 'STP_EXTERNAL|GLOBAL' hold enabled >/dev/null"
	holdDel    = "sudo sonic-db-cli CONFIG_DB DEL 'STP_EXTERNAL|GLOBAL' >/dev/null"
	holdGone   = "for i in $(seq 50); do [ -z \"$(sonic-db-cli STATE_DB HGET 'STP_TABLE|GLOBAL' hold_instance)\" ] && break; sleep 0.1; done"
	configSave = "sudo config save -y >/dev/null"
	// A port batch's breakout takes the running row out and puts it back
	// (breakout.go): the batch ends in its own save.
	holdOutCommand  = "sonic-db-cli CONFIG_DB del 'STP_EXTERNAL|GLOBAL'"
	holdBackCommand = "sonic-db-cli CONFIG_DB hset 'STP_EXTERNAL|GLOBAL' hold enabled"
)

// holdSteps are the batch's writes for the hold: pre before l2d's config and
// restart (the removal, so l2d never lets a VLAN go into the holding
// instance), post after them (the write, once l2d runs to place the VLANs).
// Nothing for a capture without the section.
func holdSteps(h *l2Hold, on bool) (pre, post []string) {
	if h == nil {
		return nil, nil
	}
	switch {
	case on && !h.complete():
		if h.Running != "enabled" {
			post = append(post, holdSet)
		}
		post = append(post, configSave)
	case !on && h.present():
		if h.Running == "enabled" {
			pre = append(pre, holdDel)
			if h.Instance != "" {
				pre = append(pre, holdGone)
			}
		}
		pre = append(pre, configSave)
	}
	return pre, post
}

// releaseHold removes the hold alone, where l2d is not to run spanning tree
// and the rest of applyL2 has nothing to write.
func (c *Collector) releaseHold(ctx context.Context, in l2Inst, why string) (int, error) {
	pre, _ := holdSteps(in.Hold, false)
	if len(pre) == 0 {
		return 0, nil
	}
	c.Log.Printf("sonic apply l2: VLAN hold off (%s)", why)
	if _, err := c.run(ctx, l2Command, "set -e\n"+strings.Join(pre, "\n")+"\n"); err != nil {
		return 0, fmt.Errorf("sonic apply l2: remove the VLAN hold: %w", err)
	}
	c.mu.Lock()
	if c.state != nil && c.state.l2.Hold != nil {
		next := c.state.clone()
		h := *next.l2.Hold
		h.Running, h.Saved, h.Instance = "", "", ""
		next.l2.Hold = &h
		c.state = next
	}
	c.mu.Unlock()
	return 1, nil
}

func parseL2Inst(body string) l2Inst {
	var in l2Inst
	body = strings.TrimSpace(body)
	if body == "" || body == "error" {
		return in
	}
	if err := json.Unmarshal([]byte(body), &in); err != nil {
		return l2Inst{}
	}
	in.present = true
	return in
}

// canRun: the switch can run disunified-l2d -- mstpd is there, or it can
// be built there.
func (in l2Inst) canRun() bool { return in.present && (in.Mstpd != "" || in.Docker) }

// canDot1X: the switch can run the 802.1X authenticator -- hostapd is
// there, or it can be built there -- and the collector reports it.
func (in l2Inst) canDot1X() bool {
	return in.canRun() && in.Hostapd != nil && (*in.Hostapd != "" || in.Docker)
}

func (in l2Inst) hostapd() string {
	if in.Hostapd == nil {
		return ""
	}
	return *in.Hostapd
}

// l2Want is the controller's intent, assembled from ApplyDevice (the bridge)
// and ApplyPorts (the ports); written only once both have been seen.
type l2Want struct {
	stpSet   bool
	stpCalls int // ApplyDevice calls so far, each followed by ApplyPorts when ports are written
	stp      bool
	version  string
	priority int
	portsSet bool
	ports    map[string]l2Port
	guard    []string
	macLock  map[string][]string // secured bridge port -> allowed MACs
	// dot1x: controlled interface -> mode, from the
	// ports; dot1xSet/dot1xOn/dot1xServers from the device.
	dot1x        map[string]string
	dot1xIdle    map[string]int
	dot1xSet     bool
	dot1xOn      bool
	dot1xServers []devicemodel.RADIUSServer
	dot1xDyn     bool
	// dot1xHold, dot1xAnchor, dot1xNative and dot1xVLANs: l2Dot1X's, as
	// l2SetPorts last took them from the Collector (0 = no hold VLAN).
	dot1xHold, dot1xAnchor, dot1xNative int
	dot1xVLANs                          map[string]heldVLANs
	nasIP                               string
	// secretWritten is the sha256 of the secrets file this bridge last
	// wrote (kept in memory only: nothing readable on the switch derives
	// from a secret); "" = not written since the bridge started.
	secretWritten     string
	hostapdBuildTried time.Time
	// storm: a port asks for broadcast or multicast storm control, which
	// l2d watches (§11.21) -- it runs for that alone.
	storm bool
	// stpOffSeen: the push had STP off since the dead-man last fired,
	// which re-arms a first enable.
	stpOffSeen bool
	// desired is the last port push l2SetPorts took (this device's own):
	// a lane switch's batch changes the bridge ports under it, and
	// ApplyLanes derives the per-port intent again from it.
	desired     []devicemodel.PortDesired
	buildTried  time.Time
	deadmanSeen string
}

// anyPortSetting: a port asks for BPDU guard, STP off, or loop protection.
func (w *l2Want) anyPortSetting() bool {
	if len(w.guard) > 0 || len(w.macLock) > 0 || len(w.dot1xPorts()) > 0 {
		return true
	}
	for _, p := range w.ports {
		if p.BPDUGuard || !p.Enabled {
			return true
		}
	}
	return false
}

func (w *l2Want) conf() l2Conf {
	c := l2Conf{
		STP:       l2STP{Enabled: w.stp, Version: w.version, Priority: w.priority, Ports: w.ports},
		LoopGuard: l2Guard{Enabled: len(w.guard) > 0, Threshold: loopThreshold, Interval: loopInterval, Hold: loopHold, Ports: w.guard},
		DHCPRate:  l2DHCPRate{Enabled: true, Threshold: dhcpRateThreshold, Rate: dhcpRateCoPP},
	}
	if len(w.macLock) > 0 {
		c.MacLock = &l2MacLock{Ports: w.macLock}
	}
	if ports := w.dot1xPorts(); len(ports) > 0 {
		d := &l2Dot1X{Ports: ports, NASIP: w.nasIP, Servers: []l2RADIUS{}}
		for n, t := range w.dot1xIdle {
			if ports[n] == string(devicemodel.Dot1XMACBased) && t > 0 {
				if d.IdleTimeout == nil {
					d.IdleTimeout = map[string]int{}
				}
				d.IdleTimeout[n] = t
			}
		}
		for _, s := range w.dot1xServers {
			d.Servers = append(d.Servers, l2RADIUS{IP: s.Addr, Port: s.Port})
		}
		if w.dot1xHold > 0 {
			d.HoldVLAN, d.AnchorVLAN, d.NativeVLAN, d.DynVLAN = w.dot1xHold, w.dot1xAnchor, w.dot1xNative, w.dot1xDyn
			for n, m := range ports {
				if h, ok := w.dot1xVLANs[n]; ok && devicemodel.Dot1XMode(m).Closed() {
					if d.VLANs == nil {
						d.VLANs = map[string]heldVLANs{}
					}
					d.VLANs[n] = h
				}
			}
		}
		c.Dot1X = d
	}
	if c.STP.Version == "" {
		c.STP.Version = "rstp"
	}
	if c.STP.Priority == 0 {
		c.STP.Priority = 32768
	}
	return c
}

// dot1xPorts is the controlled interfaces while the device's 802.1X is on.
func (w *l2Want) dot1xPorts() map[string]string {
	if !w.dot1xOn || len(w.dot1x) == 0 {
		return nil
	}
	return w.dot1x
}

// dot1xSecrets is the secrets file's body: one per server, in order.
func (w *l2Want) dot1xSecrets() string {
	var b strings.Builder
	for _, s := range w.dot1xServers {
		b.WriteString(s.Secret + "\n")
	}
	return b.String()
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// l2SetSTP records the bridge-level intent (ApplyDevice).
func (c *Collector) l2SetSTP(d devicemodel.DeviceDesired) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !d.STPSet {
		return
	}
	c.l2.stpSet = true
	c.l2.stpCalls++
	c.l2.stp = d.STPEnabled
	c.l2.version = strings.ToLower(d.STPMode)
	c.l2.priority = d.STPPriority
	if !d.STPEnabled {
		c.l2.stpOffSeen = true
	}
}

// l2SetDot1X records the device's 802.1X (ApplyDevice) and the address the
// switch is managed at, its NAS address toward the RADIUS servers.
func (c *Collector) l2SetDot1X(d devicemodel.DeviceDesired, nasIP string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if d.Dot1X == nil {
		return
	}
	c.l2.dot1xSet = true
	c.l2.dot1xOn = d.Dot1X.Enabled && len(d.Dot1X.Servers) > 0
	c.l2.dot1xServers = append([]devicemodel.RADIUSServer(nil), d.Dot1X.Servers...)
	c.l2.dot1xDyn = d.Dot1X.DynVLAN
	c.l2.nasIP = nasIP
}

// nasAddr is the switch's own address as the RADIUS servers' NAS, when the
// bridge reaches it at an IP literal; "" leaves hostapd's default.
func nasAddr(dial string) string {
	if ip := net.ParseIP(dial); ip != nil {
		return ip.String()
	}
	return ""
}

// dot1xPorts is each controlled port's 802.1X mode per interface (a
// force-authorised one too: l2d leaves it open, and the read side reports
// the mode from it). A port in an
// aggregate is not controlled (hostapd authenticates one netdev; UniFi
// offers 802.1X on an aggregate nowhere captured): it is left out here and
// in the plan, which keeps it open.
func dot1xPorts(desired []devicemodel.PortDesired, ifnames map[int][]string, st *swState) (map[string]string, map[string]int) {
	out, idle := map[string]string{}, map[string]int{}
	for _, d := range desired {
		ifs := ifnames[d.Index]
		if d.Dot1X == "" || len(ifs) == 0 || d.LAG > 0 || st.lagOf(ifs[0]) != "" {
			continue
		}
		for _, n := range ifs {
			out[n] = string(d.Dot1X)
			if d.Dot1X == devicemodel.Dot1XMACBased && d.Dot1XIdleTimeout > 0 {
				idle[n] = d.Dot1XIdleTimeout
			}
		}
	}
	if len(out) == 0 {
		return nil, nil
	}
	if len(idle) == 0 {
		idle = nil
	}
	return out, idle
}

// l2SetPorts records the per-port intent (ApplyPorts): each kernel bridge
// port a cage's interfaces make -- an interface, or the PortChannel it is a
// member of. A split cage's lanes can be in several PortChannels and in
// none (a lane switch's aggregate of lanes 2-4 leaves lane 1 a bridge port
// of its own), so every interface is looked at, not only the first. The
// settings are the cage's: the lane switch claims no STP (breakout.md §0),
// so the parent's push is the only one that carries them, and they cover
// every lane of the cage, in an aggregate or not (breakout.md §14).
func (c *Collector) l2SetPorts(desired []devicemodel.PortDesired, st *swState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.l2.desired = slices.Clone(desired)
	ports := map[string]l2Port{}
	var guard []string
	lock := map[string][]string{}
	seen := map[string]bool{}
	for _, d := range desired {
		ifs := c.ifnames[d.Index]
		if len(ifs) == 0 {
			continue
		}
		edge := d.STPEdgeMode
		if edge == "" {
			edge = "auto"
		}
		pc := l2Port{Enabled: !d.STPEdge, Edge: edge, BPDUGuard: d.BPDUGuard}
		var names []string
		for _, ifc := range ifs {
			n := ifc
			if lag := st.lagOf(ifc); lag != "" {
				n = lag
			}
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
		for _, n := range names {
			if seen[n] {
				continue // a PortChannel takes its lowest member's settings
			}
			seen[n] = true
			ports[n] = pc
			if d.LoopProtect {
				guard = append(guard, n)
			}
			if d.PortSecurity {
				lock[n] = allowedMACs(d.AllowedMACs)
			}
		}
	}
	sort.Strings(guard)
	if len(lock) == 0 {
		lock = nil
	}
	c.l2.portsSet, c.l2.ports, c.l2.guard, c.l2.macLock = true, ports, guard, lock
	c.l2.dot1x, c.l2.dot1xIdle = dot1xPorts(desired, c.ifnames, st)
	c.l2.dot1xHold, c.l2.dot1xAnchor = c.dot1xHold()
	c.l2.dot1xNative, c.l2.dot1xVLANs = c.NativeVLAN, maps.Clone(c.dot1xVLANs)
	c.l2.storm = stormWatched(desired, st.psample)
}

// allowedMACs is a port's list as l2d compares it: lower case, sorted, no
// duplicates, never nil (an empty list allows nothing).
func allowedMACs(macs []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, m := range macs {
		m = strings.ToLower(m)
		if !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	sort.Strings(out)
	return out
}

// applyL2 brings disunified-l2d's installation and config in line with the
// intent. It returns the number of writes it made.
func (c *Collector) applyL2(ctx context.Context) (int, error) {
	c.mu.Lock()
	st := c.state
	w := c.l2
	c.mu.Unlock()
	if st == nil || st.stpFeature {
		return 0, nil
	}
	in := st.l2
	if !c.L2 || !in.canRun() {
		if (w.stpSet && w.stp) || w.anyPortSetting() {
			why := "the collector reported no disunified-l2d state (an older collect.py)"
			switch {
			case !c.L2:
				why = "disunified-l2d is off for this device (options.l2d: off)"
			case in.present:
				why = "the switch has no mstpd and no docker to build it"
			}
			c.warnOnce("l2 cannot", "sonic: spanning tree, BPDU guard, loop protection or MAC locking requested, but this image has no STP daemon (no FEATURE|stp) and %s; not written (a MAC Address Filter is still enforced, its violations go uncounted)", why)
		}
		if in.present {
			return c.releaseHold(ctx, in, "disunified-l2d cannot run here")
		}
		return 0, nil
	}
	if !w.stpSet || !w.portsSet {
		if w.stpSet && w.stpCalls > 1 {
			c.warnOnce("l2 no ports", "sonic: no port settings from the controller yet (control.ports off, or the port writes fail): spanning tree, loop protection, storm detection and 802.1X are left as they are, because their settings are per port")
		}
		return 0, nil
	}
	want := w.conf()
	need := want.STP.Enabled || want.LoopGuard.Enabled || w.storm || want.MacLock != nil || want.Dot1X != nil
	if !need && in.Conf == nil {
		return c.releaseHold(ctx, in, "nothing for disunified-l2d to run") // nothing wanted, nothing installed
	}
	if in.Conf != nil && in.Conf.Deadman != "" {
		if in.Conf.Deadman != w.deadmanSeen {
			c.mu.Lock()
			c.l2.deadmanSeen, c.l2.stpOffSeen = in.Conf.Deadman, false
			c.mu.Unlock()
			w.stpOffSeen = false
		}
		if want.STP.Enabled && !w.stpOffSeen {
			c.warnOnce("l2 deadman "+in.Conf.Deadman, "sonic: the switch's dead-man timer undid spanning tree at %s (the switch did not answer a fresh connection after it came up); not enabled again until STP is turned off and on in UniFi (docs/drivers/sonic.md §11.5)", in.Conf.Deadman)
			want.STP.Enabled = false
			want.Deadman = in.Conf.Deadman
		}
	}
	started := 0
	if want.STP.Enabled && in.Mstpd == "" {
		want.STP.Enabled = false
		switch {
		case in.Build == "running":
			c.warnOnce("l2 building", "sonic: mstpd is being built on the switch; spanning tree comes up once it is installed")
		case !in.Docker:
			c.warnOnce("l2 nodocker", "sonic: spanning tree requested, but the switch has no mstpd and no docker to build it; not enabled")
		case time.Since(w.buildTried) < 10*time.Minute:
			if strings.HasPrefix(in.Build, "failed") {
				c.warnOnce("l2 build "+in.Build, "sonic: building mstpd on the switch %s; retried every 10 minutes", in.Build)
			}
		default:
			c.mu.Lock()
			c.l2.buildTried = time.Now()
			c.mu.Unlock()
			c.Log.Printf("sonic apply l2: building mstpd %s on the switch (static, from the upstream source, in a throwaway alpine container; about a minute)", mstpdVersion)
			if _, err := c.run(ctx, mstpdBuildCommand, mstpdBuildHostScript()); err != nil {
				return 0, fmt.Errorf("sonic apply l2: start the mstpd build: %w", err)
			}
			started = 1
		}
		if !want.LoopGuard.Enabled && !w.storm && want.MacLock == nil && want.Dot1X == nil && in.Conf == nil {
			// installed once mstpd is there; until then no VLAN may be held
			// (a new image's first boot without the mstpd binaries: the
			// build needs the network the hold would keep down)
			n, err := c.releaseHold(ctx, in, "no mstpd yet")
			return started + n, err
		}
	}
	// A RADIUS-assigned VLAN needs a hostapd that reads it (§11.26.16): one
	// built before 2026-12-01 (CONFIG_NO_VLAN) admits an 802.1X host to the
	// port's own VLANs whatever its accept names, so l2d refuses 802.1X hosts
	// there until it is rebuilt (MAC Address hosts are l2d's own).
	stale := want.Dot1X != nil && want.Dot1X.DynVLAN && want.Dot1X.eapPorts() && in.hostapd() != "" &&
		in.HostapdVLAN != nil && !*in.HostapdVLAN
	if stale {
		c.warnOnce("dot1x hostapd vlan", "sonic: the switch's hostapd was built without VLAN parsing and the RADIUS profile assigns VLANs; rebuilding it (802.1X hosts are refused until then; MAC Address hosts are not affected)")
	}
	if want.Dot1X.authenticates() && (in.hostapd() == "" || stale) {
		// The ports stay closed (CONFIG_DB learn_mode drop, the plan's);
		// nobody is admitted until hostapd is there.
		switch {
		case in.HostapdBuild == "running":
			c.warnOnce("dot1x building", "sonic: hostapd is being built on the switch; 802.1X authenticates once it is installed (the controlled ports stay closed until then)")
		case !in.Docker:
			c.warnOnce("dot1x nodocker", "sonic: 802.1X requested, but the switch has no hostapd and no docker to build it; the controlled ports stay closed")
		case time.Since(w.hostapdBuildTried) < 10*time.Minute:
			if strings.HasPrefix(in.HostapdBuild, "failed") {
				c.warnOnce("dot1x build "+in.HostapdBuild, "sonic: building hostapd on the switch %s; retried every 10 minutes", in.HostapdBuild)
			}
		default:
			c.mu.Lock()
			c.l2.hostapdBuildTried = time.Now()
			c.mu.Unlock()
			c.Log.Printf("sonic apply l2: building hostapd %s on the switch (static, from the upstream source, in a throwaway alpine container; about a minute)", hostapdVersion)
			if _, err := c.run(ctx, hostapdBuildCommand, hostapdBuildHostScript()); err != nil {
				return started, fmt.Errorf("sonic apply l2: start the hostapd build: %w", err)
			}
			started++
		}
	}

	holdPre, holdPost := holdSteps(in.Hold, want.STP.Enabled)
	steps := append([]string(nil), holdPre...)
	files := []struct{ path, mode, body string }{
		{l2dPath, "0755", l2dScript},
		{bridgeSTP, "0755", bridgeSTPScript},
		{l2dUnitPath, "0644", l2dUnit},
		{leaveUnitPath, "0644", leaveUnit},
	}
	unitChanged, leaveChanged := false, false
	for _, f := range files {
		if in.Files[f.path] == sha(f.body) {
			continue
		}
		steps = append(steps, installFile(f.path, f.mode, f.body))
		unitChanged = unitChanged || f.path == l2dUnitPath
		leaveChanged = leaveChanged || f.path == leaveUnitPath
	}
	if unitChanged || leaveChanged {
		steps = append(steps, "sudo systemctl daemon-reload")
	}
	if unitChanged {
		steps = append(steps, "sudo systemctl enable disunified-l2d >/dev/null 2>&1")
	}
	steps = append(steps, c.leaveSteps(in, leaveChanged)...)
	// The RADIUS secrets: written whenever this bridge has not written
	// these since it started (nothing on the switch that the bridge can
	// read derives from them, so there is nothing to compare against), and
	// when the switch no longer has the file.
	secretSHA := ""
	if want.Dot1X != nil {
		secretSHA = sha(w.dot1xSecrets())
	}
	secretChanged := secretSHA != "" && (secretSHA != w.secretWritten || (in.Dot1XSecret != nil && !*in.Dot1XSecret))
	if secretChanged {
		steps = append(steps, installFile(dot1xSecretPath, "0600", w.dot1xSecrets()))
	}
	// No port controlled: the secrets go from the switch too (seen live
	// 2026-11-15: the file outlived 802.1X going off, §11.26.6) -- after
	// l2d has the config without 802.1X (below).
	secretGone := secretSHA == "" && (w.secretWritten != "" || (in.Dot1XSecret != nil && *in.Dot1XSecret))
	confChanged := in.Conf == nil || !sameConf(*in.Conf, want)
	confBody := ""
	if confChanged {
		b, _ := json.MarshalIndent(want, "", "  ")
		confBody = string(b) + "\n"
		steps = append(steps, installFile(l2ConfPath, "0644", confBody))
	}
	// A first enable runs under a dead-man timer that tears STP down again
	// unless a fresh connection cancels it (§11.3).
	running := in.Service == "active"
	arm := want.STP.Enabled && !(running && in.Conf != nil && in.Conf.STP.Enabled)
	// A timer an earlier enable left running (its confirmation gave up before
	// the switch was ready) would still undo a spanning tree that works by now.
	confirm := arm || (want.STP.Enabled && in.Deadman == "active")
	if arm {
		steps = append(steps,
			"sudo systemctl stop disunified-l2d-deadman.timer >/dev/null 2>&1 || true",
			fmt.Sprintf("sudo systemd-run --quiet --unit=disunified-l2d-deadman --on-active=%d /usr/bin/python3 %s --deadman", int(l2DeadmanAfter.Seconds()), l2dPath))
	}
	reloaded := false
	switch {
	case !running || unitChanged || in.Files[l2dPath] != sha(l2dScript):
		steps = append(steps, "sudo systemctl restart disunified-l2d")
	case confChanged || secretChanged:
		steps = append(steps, "sudo systemctl reload disunified-l2d")
		reloaded = true
	}
	if secretGone {
		// The secrets go only once l2d is done with the config that still
		// had 802.1X: a running l2d reads them at every pass, and one that
		// still had the old config logged "no RADIUS secret" once at every
		// switch-off (seen live 2026-11-15 and 2026-12-02; §11.26.17). A
		// restarted l2d reads the new config first; a reloaded one names it
		// in l2dConfTaken once a pass with it is over. Removing them opens
		// no port, so after 5 s they go anyway.
		if reloaded && confChanged {
			steps = append(steps, confTakenWait(sha(confBody)))
		}
		steps = append(steps, "sudo rm -f "+dot1xSecretPath)
	}
	steps = append(steps, holdPost...)
	if len(steps) == 0 {
		if confirm {
			return started, c.confirmSTP(ctx)
		}
		return started, nil
	}
	hold := ""
	switch {
	case len(holdPost) > 0:
		hold = "VLAN hold on"
	case len(holdPre) > 0:
		hold = "VLAN hold off"
	}
	summary := hold
	if len(steps) > len(holdPre)+len(holdPost) {
		summary = l2Summary(in, want, confChanged || secretChanged, arm)
		if hold != "" {
			summary += "; " + hold
		}
	}
	c.Log.Printf("sonic apply l2: %s", summary)
	if _, err := c.run(ctx, l2Command, "set -e\n"+strings.Join(steps, "\n")+"\n"); err != nil {
		return 0, fmt.Errorf("sonic apply l2: %w", err)
	}
	c.mu.Lock()
	if secretChanged || secretGone {
		c.l2.secretWritten = secretSHA
	}
	if c.state == st {
		next := st.clone()
		next.l2.Conf = &want
		next.l2.Service = "active"
		if secretChanged || secretGone {
			has := secretSHA != ""
			next.l2.Dot1XSecret = &has
		}
		for _, f := range files {
			next.l2.Files[f.path] = sha(f.body)
		}
		if arm {
			next.l2.Deadman = "active"
		}
		if next.l2.Hold != nil && (len(holdPre) > 0 || len(holdPost) > 0) {
			h := *next.l2.Hold
			if len(holdPost) > 0 {
				h.Running, h.Saved = "enabled", "enabled"
			} else {
				h.Running, h.Saved, h.Instance = "", "", ""
			}
			next.l2.Hold = &h
		}
		next.l2.Leave = leaveAfter(in.Leave)
		c.state = next
	}
	c.mu.Unlock()
	if confirm {
		return 1, c.confirmSTP(ctx)
	}
	return 1, nil
}

// sameConf compares two configs as l2.json holds them: an empty map and none
// are the same there.
func sameConf(a, b l2Conf) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// confirmSTP is confirmL2, and what is known of the timer after it.
func (c *Collector) confirmSTP(ctx context.Context) error {
	if err := c.confirmL2(ctx); err != nil {
		return fmt.Errorf("sonic apply l2: %w (the switch undoes spanning tree by itself after %s)", err, l2DeadmanAfter)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state != nil {
		next := c.state.clone()
		next.l2.Deadman = "inactive"
		c.state = next
	}
	return nil
}

// leaveSteps are the batch's steps for the stop hooks (docs/drivers/sonic.md
// §11.47): the leave unit enabled when its file is new or changed, and
// started where it is not running while swss and syncd both run (its start
// does nothing; its stop is the leave, so it is never restarted -- a changed
// unit file takes effect at the daemon-reload). In a swss or syncd restart
// the unit is down by design (PartOf) and swss's start brings it back
// (WantedBy): a start from here then raced the restart's own jobs (the lab
// VS, 2026-12-03: "Job for ... failed" while swss stopped). The platform's
// reboot pre-check is written where there is none or it is ours and differs;
// one that is not ours is left alone, with a warning.
func (c *Collector) leaveSteps(in l2Inst, unitChanged bool) []string {
	var steps []string
	lv := in.Leave
	// reenable: a changed [Install] section leaves the old unit's wants
	// link behind with a plain enable (the first build's WantedBy=sonic.target
	// was an ordering cycle that stopped the boot, §11.47.2)
	if unitChanged {
		steps = append(steps, "sudo systemctl reenable disunified-leave >/dev/null 2>&1")
	}
	if leaveStart(lv) {
		// --no-block: a swss restart or config reload that began after this
		// collect cancels a waiting start ("Job for disunified-leave.service
		// canceled", the lab VS) and held the batch for seconds; queued, the
		// start runs once swss's stop is over, which does no harm
		steps = append(steps, "sudo systemctl start --no-block disunified-leave")
	}
	if lv == nil || lv.PreCheck == "" {
		return steps
	}
	switch {
	case lv.PreCheckSHA == sha(leavePreCheckScript):
	case lv.PreCheckSHA == "" || lv.PreCheckOurs:
		steps = append(steps, installFile(lv.PreCheck, "0755", leavePreCheckScript))
	default:
		c.warnOnce("leave pre-check "+lv.PreCheckSHA, "sonic: %s is not the bridge's (no disunified-leave marker); left as it is, so a reboot through SONiC's reboot script stops syncd with the ports still up (docs/drivers/sonic.md §11.47)", lv.PreCheck)
	}
	return steps
}

// leaveStart: the leave unit is to be started (down while swss and syncd run).
func leaveStart(lv *l2Leave) bool {
	return lv != nil && lv.Swss == "active" && lv.Syncd == "active" &&
		(lv.Unit == "inactive" || lv.Unit == "failed" || lv.Unit == "")
}

// leaveAfter is the hooks' state once leaveSteps ran.
func leaveAfter(lv *l2Leave) *l2Leave {
	if lv == nil {
		return nil
	}
	next := *lv
	if leaveStart(lv) {
		next.Unit = "active"
	}
	if lv.PreCheck != "" && (lv.PreCheckSHA == "" || lv.PreCheckOurs) {
		next.PreCheckSHA, next.PreCheckOurs = sha(leavePreCheckScript), true
	}
	return &next
}

// confirmL2 dials the switch afresh once spanning tree is up and, if it
// answers and mstpd runs, cancels the dead-man timer through that
// connection. A first enable starts every port discarding: the root port
// forwards again as soon as the root's next BPDU arrives (hello 2 s). On
// the switch itself (transport local) the fresh runner is a fresh process,
// and the proof is the probe between the check and the cancel: the switch
// still reaches the probe address over the uplink.
func (c *Collector) confirmL2(ctx context.Context) error {
	if c.Redial == nil {
		return fmt.Errorf("no way to dial the switch afresh; the dead-man timer stays")
	}
	var last error
	for i := 0; i < 10; i++ {
		select {
		case <-ctx.Done():
			return fmt.Errorf("spanning tree not confirmed: %v", ctx.Err())
		case <-time.After(c.l2Wait()):
		}
		r := c.Redial(c.Dial)
		out, err := r.Run(ctx, l2CheckCommand, "")
		if err == nil && strings.TrimSpace(out) != "running" {
			err = fmt.Errorf("mstpd %q", strings.TrimSpace(out))
		}
		// On the switch itself a fresh runner proves nothing about the
		// uplink: the switch must still reach the probe address.
		if err == nil && c.Probe != nil {
			if perr := c.Probe(ctx, c.ProbeAddr, ""); perr != nil {
				err = fmt.Errorf("mstpd runs, but the switch does not reach %s (%v)", c.ProbeAddr, perr)
			}
		}
		if err == nil {
			_, err = r.Run(ctx, l2DeadmanCancel, "")
		}
		r.Close()
		if err == nil {
			if c.Probe != nil {
				c.Log.Printf("sonic apply l2: spanning tree up, the switch reaches %s; dead-man timer cancelled", c.ProbeAddr)
			} else {
				c.Log.Printf("sonic apply l2: spanning tree up, the switch answers a fresh connection; dead-man timer cancelled")
			}
			return nil
		}
		last = err
	}
	return fmt.Errorf("spanning tree not confirmed: %v", last)
}

// l2Wait is the pause before each confirmation attempt (tests set it to 0).
func (c *Collector) l2Wait() time.Duration {
	if c.L2Wait != nil {
		return *c.L2Wait
	}
	return 5 * time.Second
}

func l2Summary(in l2Inst, want l2Conf, confChanged, arm bool) string {
	var parts []string
	if in.Conf == nil {
		parts = append(parts, "install disunified-l2d")
	}
	if confChanged {
		guard := "off"
		if want.LoopGuard.Enabled {
			guard = fmt.Sprintf("%d ports", len(want.LoopGuard.Ports))
		}
		stp := "off"
		if want.STP.Enabled {
			stp = fmt.Sprintf("%s priority %d", want.STP.Version, want.STP.Priority)
		}
		lock := "off"
		if want.MacLock != nil {
			lock = fmt.Sprintf("%d ports", len(want.MacLock.Ports))
		}
		dot1x := "off"
		if want.Dot1X != nil {
			dot1x = fmt.Sprintf("%d ports, %d RADIUS servers", len(want.Dot1X.Ports), len(want.Dot1X.Servers))
		}
		parts = append(parts, fmt.Sprintf("config: spanning tree %s, loop protection %s, MAC locking %s, 802.1X %s", stp, guard, lock, dot1x))
	}
	if arm {
		parts = append(parts, fmt.Sprintf("first enable under a %s dead-man timer", l2DeadmanAfter))
	}
	if len(parts) == 0 {
		parts = append(parts, "update disunified-l2d")
	}
	return strings.Join(parts, "; ")
}

// confTakenWait waits, at most 5 s, until the running l2d names the config
// whose sha256 is digest as the one it last finished a pass with.
func confTakenWait(digest string) string {
	return fmt.Sprintf(`for i in $(seq 50); do [ "$(cat %s 2>/dev/null)" = %s ] && break; sleep 0.1; done`, l2dConfTaken, digest)
}

// installFile writes body to path (base64 keeps quoting out of the line). The
// file takes its name only once it is whole and on the disk: a full disk or a
// power cut leaves the old one, never half a new one. The list ends in an exit
// of its own, because set -e ignores a failure inside a && list.
func installFile(path, mode, body string) string {
	b64 := base64.StdEncoding.EncodeToString([]byte(body))
	return fmt.Sprintf("t=$(mktemp) && echo %s | base64 -d > \"$t\" && sudo install -D -m %s \"$t\" %[3]s.new && sudo sync %[3]s.new && sudo mv -f %[3]s.new %[3]s && rm -f \"$t\" || { rm -f \"$t\"; exit 1; }", b64, mode, path)
}

// mstpdVersion is the upstream release build-mstpd.sh fetches.
const mstpdVersion = "0.2.0"

// mstpdBuildHostScript starts the build in a transient unit and returns:
// the build outlives the SSH session and the apply budget, and the next
// collects read its outcome (collect.py: l2d.build, l2d.mstpd).
func mstpdBuildHostScript() string {
	var b strings.Builder
	b.WriteString("set -e\n")
	fmt.Fprintf(&b, "sudo mkdir -p %s\n", mstpdBuildIn)
	b.WriteString(installFile(mstpdBuildIn+"/build.sh", "0755", buildMstpdScript) + "\n")
	host := strings.Join([]string{
		"#!/bin/sh",
		"# disunified: builds mstpd for this switch (docs/drivers/sonic.md 11.5)",
		"d=" + mstpdBuildIn,
		"echo running > $d/status",
		"if docker run --rm --network host -v $d:/out " + alpineImage + " sh /out/build.sh > $d/build.log 2>&1 &&",
		"   install -m 0755 $d/mstpd $d/mstpctl /usr/local/sbin/; then",
		"  echo ok > $d/status",
		"else",
		"  echo \"failed: $(tail -n 1 $d/build.log)\" > $d/status",
		"fi",
		// by its digest: a name:tag@digest reference removes nothing (seen live)
		"docker rmi " + alpineDigestRef + " >/dev/null 2>&1 || true",
		"",
	}, "\n")
	b.WriteString(installFile(mstpdBuildIn+"/host.sh", "0755", host) + "\n")
	b.WriteString("sudo systemd-run --quiet --collect --unit=disunified-mstpd-build /bin/sh " + mstpdBuildIn + "/host.sh\n")
	return b.String()
}

// hostapdVersion is the upstream release build-hostapd.sh fetches.
const hostapdVersion = "2.11"

// hostapdVLANMarker is installed beside a hostapd built with VLAN parsing
// (build-hostapd.sh since 2026-12-01; l2d reads it too). The root file
// system, like the binary: an image install takes both.
const hostapdVLANMarker = "/usr/local/lib/disunified/hostapd.vlan"

// hostapdBuildHostScript starts hostapd's build as mstpdBuildHostScript
// starts mstpd's (collect.py: l2d.hostapd, l2d.hostapd_build).
func hostapdBuildHostScript() string {
	var b strings.Builder
	b.WriteString("set -e\n")
	fmt.Fprintf(&b, "sudo mkdir -p %s\n", hostapdBuildIn)
	b.WriteString(installFile(hostapdBuildIn+"/build.sh", "0755", buildHostapdScript) + "\n")
	b.WriteString(installFile(hostapdBuildIn+"/host.sh", "0755", hostapdHostSh()) + "\n")
	b.WriteString("sudo systemd-run --quiet --collect --unit=disunified-hostapd-build /bin/sh " + hostapdBuildIn + "/host.sh\n")
	return b.String()
}

// hostapdHostSh is the build's host side: the container, the install of the
// binaries and the VLAN marker, the status the collector reads.
func hostapdHostSh() string {
	return strings.Join([]string{
		"#!/bin/sh",
		"# disunified: builds hostapd for this switch (docs/drivers/sonic.md 11.26)",
		"d=" + hostapdBuildIn,
		"echo running > $d/status",
		"if docker run --rm --network host -v $d:/out " + alpineImage + " sh /out/build.sh > $d/build.log 2>&1 &&",
		"   install -m 0755 $d/hostapd $d/hostapd_cli /usr/local/sbin/ &&",
		"   install -D -m 0644 $d/hostapd.vlan " + hostapdVLANMarker + "; then",
		"  echo ok > $d/status",
		"else",
		"  echo \"failed: $(tail -n 1 $d/build.log)\" > $d/status",
		"fi",
		"docker rmi " + alpineDigestRef + " >/dev/null 2>&1 || true",
		"",
	}, "\n")
}

// alpineImage is the build container, pinned by digest; alpineDigestRef is
// the same image as `docker rmi` takes it.
const (
	alpineImage     = "alpine:3.20@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc"
	alpineDigestRef = "alpine@sha256:d9e853e87e55526f6b2917df91a2115c36dd7c696a35be12163d44e6e2a4b6bc"
)

// --- read side ---

// l2System fills the bridge-level STP fields from l2d's STATE_DB table.
func l2System(sys *devicemodel.System, db map[string]table, now time.Time) bool {
	b := db["l2_bridge"]["DUI_STP_TABLE|Bridge"]
	if b["enabled"] != "yes" {
		return false
	}
	sys.STPMode = strings.ToLower(b["version"])
	if sys.STPMode == "" {
		sys.STPMode = "rstp"
	}
	if prio, mac, ok := bridgeID(b["bridge_id"]); ok {
		sys.STPPriority = prio
		_ = mac
	}
	if _, mac, ok := bridgeID(b["root_id"]); ok {
		sys.STPRoot = mac
	}
	sys.STPTopologyChanges = atoi(b["topology_change_count"])
	if sys.STPTopologyChanges > 0 {
		if secs, err := strconv.Atoi(b["time_since_topology_change"]); err == nil {
			sys.STPLastTopologyChange = now.Add(-time.Duration(secs) * time.Second).Truncate(time.Second)
		}
	}
	return true
}

// bridgeID parses mstpd's bridge id, "8.002:00:00:00:00:01:7E": the
// priority nibble (x4096), the system id extension, the MAC.
func bridgeID(s string) (int, string, bool) {
	parts := strings.SplitN(s, ".", 3)
	if len(parts) != 3 || len(parts[2]) != 17 {
		return 0, "", false
	}
	n, err := strconv.ParseUint(parts[0], 16, 8)
	if err != nil {
		return 0, "", false
	}
	return int(n) * 4096, strings.ToLower(parts[2]), true
}

// dhcpRateCounts fills each port's Health.DHCPRateDrops from l2d's DHCP
// rate detector: the DHCP requests its lanes received above the threshold
// in any one second, summed since l2d started counting (§11.17). The frames
// were not dropped by a per-port limiter -- the image has none -- but they
// are what UniFi's alert counts: the port's DHCP over its rate.
func dhcpRateCounts(out []cagePort, db map[string]table) {
	rate := db["l2_dhcp_rate"].byName("|")
	for i := range out {
		p := &out[i].Port
		var sum uint64
		for _, name := range p.Interfaces {
			if n, err := strconv.ParseUint(rate[name]["over"], 10, 64); err == nil {
				sum += n
			}
		}
		p.Health.DHCPRateDrops = sum
	}
}

// dot1xRead fills each port's 802.1X mode from l2d's config (what was
// applied), the hosts l2d admitted and the failed attempts it counted
// (STATE_DB DUI_DOT1X_TABLE, per interface: a split cage sums its lanes).
func dot1xRead(out []cagePort, db map[string]table, conf *l2Conf) {
	st := db["l2_dot1x"].byName("|")
	for i := range out {
		p := &out[i].Port
		var fails uint64
		var auth []string
		for _, n := range p.Interfaces {
			if conf != nil && conf.Dot1X != nil && p.Dot1X == "" {
				p.Dot1X = devicemodel.Dot1XMode(conf.Dot1X.Ports[n])
			}
			if v, err := strconv.ParseUint(st[n]["failures"], 10, 64); err == nil {
				fails += v
			}
			for _, m := range strings.Split(st[n]["authorized"], ",") {
				if m != "" {
					auth = append(auth, m)
				}
			}
		}
		sort.Strings(auth)
		p.Health.Dot1XFailures, p.Dot1XAuthorized = fails, auth
	}
}

// l2Ports fills each port's STP state from l2d's STATE_DB tables: the
// kernel bridge port is the interface, or the PortChannel it is a member of.
func l2Ports(out []cagePort, db map[string]table) {
	sp := db["l2_port"].byName("|")
	guard := db["l2_guard"].byName("|")
	lock := db["l2_maclock"].byName("|")
	lags := map[string]string{}
	for k := range db["cfg_lag_member"] {
		parts := strings.Split(k, "|")
		if len(parts) == 3 {
			lags[parts[2]] = parts[1]
		}
	}
	for i := range out {
		p := &out[i].Port
		if len(p.Interfaces) == 0 {
			continue
		}
		// MAC locking counts per interface (a member's, for a PortChannel):
		// a split cage sums its lanes.
		var drops uint64
		for _, ifc := range p.Interfaces {
			n, _ := strconv.ParseUint(lock[ifc]["drops"], 10, 64)
			drops += n
		}
		p.Health.MACLockingDrops = drops
		name := p.Interfaces[0]
		if lag := lags[name]; lag != "" {
			name = lag
		}
		if g := guard[name]; g["state"] == "blocked" {
			p.Fault = "errdisabled: loop-protect (" + g["mac"] + " flapping with " + g["peer"] + ")"
		}
		s, ok := sp[name]
		if !ok {
			continue
		}
		switch st := strings.ToLower(s["state"]); st {
		case "forwarding", "learning", "discarding", "blocking", "listening", "disabled":
			p.STPState = st
		}
		switch r := strings.ToLower(s["role"]); r {
		case "root", "designated", "alternate", "backup", "disabled":
			p.STPRole = r
		}
		p.STPPathCost = atoi(s["external_port_cost"])
		if p.STPRole == "disabled" {
			// mstpd: a down port is role Disabled, discarding, at its
			// default cost; the ECS reports it disabled at cost 0.
			p.STPState, p.STPPathCost = "disabled", 0
		}
		p.BPDUGuard = s["bpdu_guard_port"] == "yes"
		p.STPOperEdge = s["oper_edge_port"] == "yes"
		p.STPEdge = s["bpdu_filter_port"] == "yes" && s["admin_edge_port"] == "yes"
		// l2d's count of the port's state changes (disabled, blocking,
		// learning, forwarding), what a UniFi switch counts: 2 per drop on a
		// port that stays discarding, 0 on one never up. Older l2d builds
		// publish only mstpd's entries into forwarding and blocking, which
		// miss the first and count 1 for the second (§11.23).
		if n, err := strconv.Atoi(s["state_changes"]); err == nil {
			p.Health.STPChanges = n
		} else {
			p.Health.STPChanges = atoi(s["num_transition_fwd"]) + atoi(s["num_transition_blk"])
		}
		// BPDU guard: an l2d that holds a tripped port down in the chip
		// publishes bpdu_guard_held, its own verdict (§11.28): mstpd's error
		// outlives the operator's Re-enable on a port with no link. Older
		// builds publish only mstpd's error.
		if held, ok := s["bpdu_guard_held"]; ok {
			if held == "yes" {
				p.Fault = "errdisabled: bpduguard"
			}
		} else if s["bpdu_guard_error"] == "yes" {
			p.Fault = "errdisabled: bpduguard"
		}
	}
}
