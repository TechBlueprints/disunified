package sonic

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// fixtureDot1X is the DX010 collected with the collector that reads
// 802.1X (2026-11-15, docs/drivers/sonic.md §11.26): disunified-l2d
// running with spanning tree on, docker present, no hostapd installed yet
// and no port controlled.
const fixtureDot1X = "../../../docs/fixtures/sonic-igmp-202511.20261115-6c8eb1cf7/collect-dot1x.txt"

func dot1xRig(t *testing.T, edit func(*FixtureRunner)) *l2Rig {
	t.Helper()
	return newL2RigAt(t, fixtureDot1X, false, edit)
}

// dot1xDevice is the device push with 802.1X on, one RADIUS server.
func dot1xDevice(on bool) devicemodel.DeviceDesired {
	d := rstp
	d.Dot1X = &devicemodel.Dot1X{Enabled: on, Servers: []devicemodel.RADIUSServer{{Addr: "192.0.2.1", Port: 1812, Secret: "0123456789abcdef0123456789abcdef"}}}
	return d
}

// dot1xPortsOf sets cage 31 to auto, 30 to force-unauthorised and 29 to
// force-authorised.
func dot1xPortsOf(d *devicemodel.PortDesired) {
	switch d.Index {
	case 31:
		d.Dot1X = devicemodel.Dot1XAuto
	case 30:
		d.Dot1X = devicemodel.Dot1XForceUnauthorized
	case 29:
		d.Dot1X = devicemodel.Dot1XForceAuthorized
	}
}

// 802.1X is claimed where disunified-l2d can run hostapd -- installed, or
// docker to build it -- and the collector reports it; never on a capture
// from before it, with options.l2d off, or with neither hostapd nor docker.
func TestDot1XClaim(t *testing.T) {
	if !dot1xRig(t, nil).c.Capabilities().Dot1X {
		t.Error("a switch that can build hostapd claims 802.1X")
	}
	if newL2Rig(t, nil).c.Capabilities().Dot1X {
		t.Error("a capture from before 802.1X (no hostapd field) claims it")
	}
	r := dot1xRig(t, nil)
	r.c.L2 = false
	if r.c.Capabilities().Dot1X {
		t.Error("options.l2d off claims 802.1X")
	}
	none := dot1xRig(t, func(fr *FixtureRunner) {
		in := fr.l2Inst()
		in.Docker = false
		fr.setL2Inst(in)
	})
	if none.c.Capabilities().Dot1X {
		t.Error("no hostapd and no docker claims 802.1X")
	}
}

// The first push with 802.1X on: the controlled ports are closed with the
// MAC filter's learn mode (the force-authorised one is not), hostapd is
// built on the switch, l2d's config lists every controlled port and the
// servers without their secrets, and the secrets go to a root-only file of
// their own -- in no log line. A second push writes nothing; 802.1X off
// opens the ports and empties l2d's section.
func TestDot1XApply(t *testing.T) {
	r := dot1xRig(t, nil)
	if _, err := r.push(rstp, r.ports(nil)); err != nil {
		t.Fatal(err)
	}
	ds := r.ports(dot1xPortsOf)
	cmds, err := r.push(dot1xDevice(true), ds)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(cmds, "\n")
	for _, want := range []string{
		"sudo sonic-db-cli CONFIG_DB hset 'PORT|Ethernet120' learn_mode drop",
		"sudo sonic-db-cli CONFIG_DB hset 'PORT|Ethernet116' learn_mode drop",
		hostapdBuildCommand,
		l2Command,
	} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q in:\n%s", want, all)
		}
	}
	if strings.Contains(all, "'PORT|Ethernet112' learn_mode") {
		t.Errorf("the force-authorised port was closed:\n%s", all)
	}
	c := r.conf()
	if c.Dot1X == nil || c.Dot1X.Ports["Ethernet120"] != "auto" || c.Dot1X.Ports["Ethernet116"] != "force_unauthorized" ||
		c.Dot1X.Ports["Ethernet112"] != "force_authorized" || len(c.Dot1X.Ports) != 3 ||
		len(c.Dot1X.Servers) != 1 || c.Dot1X.Servers[0] != (l2RADIUS{IP: "192.0.2.1", Port: 1812}) {
		t.Errorf("l2d's 802.1X section = %+v", c.Dot1X)
	}
	if strings.Contains(r.fr.L2Files[l2ConfPath], "0123456789abcdef") {
		t.Errorf("l2.json (read by the login user) holds the secret:\n%s", r.fr.L2Files[l2ConfPath])
	}
	if got := r.fr.L2Files[dot1xSecretPath]; got != "0123456789abcdef0123456789abcdef\n" {
		t.Errorf("secrets file = %q", got)
	}
	s := r.fr.L2Scripts[len(r.fr.L2Scripts)-1]
	if !strings.Contains(s, "sudo install -D -m 0600 \"$t\" "+dot1xSecretPath) || !strings.Contains(s, "sudo systemctl reload disunified-l2d") {
		t.Errorf("the secrets are root's alone and l2d reloads:\n%s", s)
	}
	if strings.Contains(r.log.String(), "0123456789abcdef") {
		t.Errorf("the secret reached the log:\n%s", r.log.String())
	}
	if !strings.Contains(r.log.String(), "802.1X 3 ports, 1 RADIUS servers") || !strings.Contains(r.log.String(), "building hostapd 2.11") {
		t.Errorf("the log names what was done:\n%s", r.log.String())
	}
	if cmds, _ := r.push(dot1xDevice(true), ds); len(cmds) != 0 {
		t.Errorf("a second push wrote %q", cmds)
	}
	snap, err := r.c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if p := port(snap, 31); p.Dot1X != devicemodel.Dot1XAuto {
		t.Errorf("port 31 reads back 802.1X %q", p.Dot1X)
	}
	if p := port(snap, 29); p.Dot1X != devicemodel.Dot1XForceAuthorized {
		t.Errorf("port 29 reads back 802.1X %q", p.Dot1X)
	}
	// 802.1X's learn mode is not a MAC filter: read as one with nothing
	// allowed, the controller's UI showed the port Disabled (§11.26.11).
	for _, i := range []int{30, 31} {
		if p := port(snap, i); p.PortSecurity || len(p.AllowedMACs) != 0 {
			t.Errorf("port %d (802.1X, closed) reads back as a MAC filter %q", i, p.AllowedMACs)
		}
	}

	// 802.1X off: the loop sends no port mode, the ports open.
	cmds, err = r.push(dot1xDevice(false), r.ports(nil))
	if err != nil {
		t.Fatal(err)
	}
	all = strings.Join(cmds, "\n")
	if !strings.Contains(all, "sudo sonic-db-cli CONFIG_DB hset 'PORT|Ethernet120' learn_mode hardware") ||
		!strings.Contains(all, "sudo sonic-db-cli CONFIG_DB hdel 'PORT|Ethernet120' learn_mode") {
		t.Errorf("802.1X off opens the port:\n%s", all)
	}
	if c := r.conf(); c.Dot1X != nil {
		t.Errorf("802.1X off leaves l2d's section %+v", c.Dot1X)
	}
	// The secrets go only after l2d has the config without 802.1X: the
	// config first, the reload, the wait for l2d to name that config as
	// taken, then the removal (§11.26.17; before, the removal came first
	// and the running l2d logged "no RADIUS secret" once).
	if err := dot1xOffOrder(r.fr.L2Scripts[len(r.fr.L2Scripts)-1]); err != nil {
		t.Error(err)
	}
	if _, ok := r.fr.L2Files[dot1xSecretPath]; ok {
		t.Errorf("802.1X off leaves the secrets file")
	}
}

// dot1xOffOrder checks a switch-off's disunified-l2 script: l2.json
// without 802.1X, the reload, the wait for l2d to take that config, and
// only then the secrets' removal.
func dot1xOffOrder(s string) error {
	lines := strings.Split(s, "\n")
	at := func(match func(string) bool) int {
		for i, l := range lines {
			if match(l) {
				return i
			}
		}
		return -1
	}
	conf := at(func(l string) bool { return strings.HasSuffix(l, `"$t" `+l2ConfPath+` && rm -f "$t"`) })
	reload := at(func(l string) bool { return l == "sudo systemctl reload disunified-l2d" })
	wait := at(confTakenRe.MatchString)
	rm := at(func(l string) bool { return l == "sudo rm -f "+dot1xSecretPath })
	if conf < 0 || reload < conf || wait < reload || rm < wait {
		return fmt.Errorf("802.1X off: want l2.json (line %d), the reload (%d), the wait for l2d to take it (%d), then the secrets removed (%d):\n%s", conf, reload, wait, rm, s)
	}
	if body := installed(s, l2ConfPath); !strings.Contains(confTakenRe.FindStringSubmatch(lines[wait])[1], sha(body)) || strings.Contains(body, `"dot1x"`) {
		return fmt.Errorf("802.1X off: the wait is not for the config written (no 802.1X):\n%s", s)
	}
	return nil
}

// installed is the body installFile writes to path in a script ("" if none).
func installed(s, path string) string {
	for _, l := range strings.Split(s, "\n") {
		if m := installRe.FindStringSubmatch(l); m != nil && m[3] == path {
			b, _ := base64.StdEncoding.DecodeString(m[1])
			return string(b)
		}
	}
	return ""
}

// A MAC filter on an 802.1X port still reads back, by its own entries.
func TestDot1XWithAMACFilter(t *testing.T) {
	r := dot1xRig(t, nil)
	ds := r.ports(func(d *devicemodel.PortDesired) {
		dot1xPortsOf(d)
		if d.Index == 31 {
			d.PortSecurity, d.AllowedMACs = true, []string{"02:00:00:00:00:01"}
		}
	})
	if _, err := r.push(dot1xDevice(true), ds); err != nil {
		t.Fatal(err)
	}
	snap, err := r.c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if p := port(snap, 31); !p.PortSecurity || len(p.AllowedMACs) != 1 || p.AllowedMACs[0] != "02:00:00:00:00:01" {
		t.Errorf("port 31: MAC filter %v %q", p.PortSecurity, p.AllowedMACs)
	}
}

// A port in an aggregate is not controlled: it stays open and l2d never
// hears of it.
func TestDot1XLeavesAnAggregateOpen(t *testing.T) {
	r := dot1xRig(t, nil)
	ds := r.ports(func(d *devicemodel.PortDesired) {
		if d.Index == 30 || d.Index == 31 {
			d.LAG = 30
			d.Dot1X = devicemodel.Dot1XAuto
		}
	})
	cmds, err := r.push(dot1xDevice(true), ds)
	if err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(cmds, "\n"); strings.Contains(all, "learn_mode drop") {
		t.Errorf("an aggregate's member was closed:\n%s", all)
	}
	if c := r.conf(); c.Dot1X != nil {
		t.Errorf("l2d was given an aggregate's member: %+v", c.Dot1X)
	}
}

// The hosts l2d admitted keep their FDB entries: the MAC filter's plan
// deletes every static entry it does not want, and l2d's are wanted while
// their port is controlled. The failed attempts reach Port.Health.
func TestDot1XKeepsAdmittedHosts(t *testing.T) {
	const row = `{
"DUI_DOT1X_TABLE|Ethernet120": {"authorized": "02:00:00:00:00:03", "failures": "4", "last_failed_mac": "02:00:00:00:00:01", "mode": "auto"}
}`
	r := dot1xRig(t, func(fr *FixtureRunner) {
		fr.setSection("l2_dot1x", row)
		fr.setSection("appl_fdb", `{
"FDB_TABLE:Vlan4094:02:00:00:00:00:03": {"port": "Ethernet120", "type": "static"}
}`)
	})
	ds := r.ports(dot1xPortsOf)
	cmds, err := r.push(dot1xDevice(true), ds)
	if err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(cmds, "\n"); strings.Contains(all, "FDB_TABLE") {
		t.Errorf("an admitted host's entry was touched:\n%s", all)
	}
	snap, err := r.c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	p := port(snap, 31)
	if p.Health.Dot1XFailures != 4 || len(p.Dot1XAuthorized) != 1 || p.Dot1XAuthorized[0] != "02:00:00:00:00:03" {
		t.Errorf("port 31: failures %d, authorised %q", p.Health.Dot1XFailures, p.Dot1XAuthorized)
	}
	if p.PortSecurity || len(p.AllowedMACs) != 0 {
		t.Errorf("port 31: the admitted host's entry read back as a MAC filter %q", p.AllowedMACs)
	}
	// The port no longer controlled: the entry goes with it.
	cmds, err = r.push(dot1xDevice(true), r.ports(nil))
	if err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(cmds, "\n"); !strings.Contains(all, `"op":"del","table":"FDB_TABLE","key":"Vlan4094:02:00:00:00:00:03"`) {
		t.Errorf("an uncontrolled port's admission stays:\n%s", all)
	}
}

// The hold VLAN (§11.26.15): with 802.1X on, a port in a closing method is
// an untagged member of the hold VLAN alone in CONFIG_DB, from the first
// push (the reserved pair made first, in a batch of its own), and the VLANs
// the controller gives it go to l2d instead; it reads back with those, the
// switch's VLAN list without the pair, and a force-authorised port keeps
// its VLANs. A second push writes nothing; a push naming a reserved id is
// refused; 802.1X off puts the ports back in their VLANs and the pair goes.
func TestDot1XHoldVLAN(t *testing.T) {
	r := dot1xRig(t, nil)
	if _, err := r.push(rstp, r.ports(nil)); err != nil {
		t.Fatal(err)
	}
	ds := r.ports(dot1xPortsOf)
	cmds, err := r.push(dot1xDevice(true), ds)
	if err != nil {
		t.Fatal(err)
	}
	all := strings.Join(cmds, "\n")
	if !containsInOrder(cmds, "sudo config vlan add -m 4092,4093", "sudo config save -y",
		"sudo config vlan member del 4094 Ethernet116", "sudo config vlan member add -u 4093 Ethernet116",
		"sudo config vlan member del 4094 Ethernet120", "sudo config vlan member add -u 4093 Ethernet120") {
		t.Errorf("the closed ports were not moved to the hold VLAN after it was made:\n%s", all)
	}
	if strings.Contains(all, "Ethernet112") && strings.Contains(all, "vlan member") {
		t.Errorf("the force-authorised port's VLANs were touched:\n%s", all)
	}
	d := r.conf().Dot1X
	if d == nil || d.HoldVLAN != 4093 || d.AnchorVLAN != 4092 || d.NativeVLAN != 4094 || d.DynVLAN ||
		len(d.VLANs) != 2 || d.VLANs["Ethernet120"].Untagged != 4094 || len(d.VLANs["Ethernet120"].Tagged) != 0 ||
		d.VLANs["Ethernet116"].Untagged != 4094 {
		t.Errorf("l2d's 802.1X section = %+v", d)
	}
	if again, _ := r.push(dot1xDevice(true), ds); len(again) != 0 {
		t.Errorf("a second push wrote %q", again)
	}
	snap, err := r.c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, i := range []int{29, 30, 31} {
		if v := port(snap, i).VLAN; v.NativeVLAN != 1 || v.Mode != "access" {
			t.Errorf("port %d reads back VLAN %+v, want the controller's (native 1)", i, v)
		}
	}
	for _, id := range snap.VLANs {
		if id == 4092 || id == 4093 {
			t.Errorf("the switch's VLAN list shows the reserved %d: %v", id, snap.VLANs)
		}
	}

	// A tagged VLAN on a closed port goes to l2d, not to CONFIG_DB.
	tagged := r.ports(func(p *devicemodel.PortDesired) {
		dot1xPortsOf(p)
		if p.Index == 31 {
			p.TaggedVLANs = []int{4000}
		}
	})
	if _, err := r.c.EnsureVLANs(context.Background(), []int{1, 4000}); err != nil {
		t.Fatal(err)
	}
	cmds, err = r.push(dot1xDevice(true), tagged)
	if err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(cmds, "\n"); strings.Contains(all, "vlan member") {
		t.Errorf("a closed port's tagged VLAN reached CONFIG_DB:\n%s", all)
	}
	if h := r.conf().Dot1X.VLANs["Ethernet120"]; h.Untagged != 4094 || len(h.Tagged) != 1 || h.Tagged[0] != 4000 {
		t.Errorf("l2d's VLANs for Ethernet120 = %+v", h)
	}

	// The reserved ids are refused in a push, as native_vlan is.
	bad := r.ports(func(p *devicemodel.PortDesired) {
		dot1xPortsOf(p)
		if p.Index == 20 {
			p.TaggedVLANs = []int{4093}
		}
	})
	if _, err := r.push(dot1xDevice(true), bad); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.log.String(), "port 20: VLAN 4093 is one of the two VLANs 802.1X reserves") {
		t.Errorf("a port naming the hold VLAN was not refused:\n%s", r.log.String())
	}
	if _, err := r.c.EnsureVLANs(context.Background(), []int{1, 4092}); err == nil || !strings.Contains(err.Error(), "802.1X reserves") {
		t.Errorf("EnsureVLANs took the anchor: %v", err)
	}

	// 802.1X off: the ports leave the hold VLAN for their own.
	cmds, err = r.push(dot1xDevice(false), r.ports(nil))
	if err != nil {
		t.Fatal(err)
	}
	if !containsInOrder(cmds, "sudo config vlan member del 4093 Ethernet116", "sudo config vlan member add -u 4094 Ethernet116") ||
		!containsInOrder(cmds, "sudo config vlan member del 4093 Ethernet120", "sudo config vlan member add -u 4094 Ethernet120") {
		t.Errorf("802.1X off did not put the ports back:\n%s", strings.Join(cmds, "\n"))
	}
}

// options.dot1x_hold_vlan off: a closed port keeps its VLANs, closed by its
// learn mode alone, and l2d's section names no hold VLAN -- the build
// before 2026-12-01.
func TestDot1XHoldVLANOff(t *testing.T) {
	r := dot1xRig(t, nil)
	r.c.Dot1XHoldVLAN, r.c.Dot1XAnchorVLAN = 0, 0
	if _, err := r.push(rstp, r.ports(nil)); err != nil {
		t.Fatal(err)
	}
	cmds, err := r.push(dot1xDevice(true), r.ports(dot1xPortsOf))
	if err != nil {
		t.Fatal(err)
	}
	if all := strings.Join(cmds, "\n"); strings.Contains(all, "vlan") || !strings.Contains(all, "'PORT|Ethernet120' learn_mode drop") {
		t.Errorf("with the hold VLAN off:\n%s", all)
	}
	if d := r.conf().Dot1X; d == nil || d.HoldVLAN != 0 || d.VLANs != nil {
		t.Errorf("l2d's section = %+v", d)
	}
}

func TestDot1XVLANOptions(t *testing.T) {
	for _, tc := range []struct {
		hold, anchor string
		native       int
		h, a         int
		bad          bool
	}{
		{"", "", 4094, 4093, 4092, false},
		{"off", "", 4094, 0, 0, false},
		{"3001", "3000", 4094, 3001, 3000, false},
		{"4094", "", 4094, 0, 0, true},
		{"4092", "", 4094, 0, 0, true},
		{"1", "", 4094, 0, 0, true},
		{"x", "", 4094, 0, 0, true},
	} {
		h, a, err := dot1xVLANOptions(tc.hold, tc.anchor, tc.native)
		if (err != nil) != tc.bad || h != tc.h || a != tc.a {
			t.Errorf("%q/%q: %d %d %v", tc.hold, tc.anchor, h, a, err)
		}
	}
}

// A RADIUS profile that assigns VLANs needs a hostapd that reads them
// (§11.26.16): one installed without the build's VLAN marker is rebuilt
// while a port takes 802.1X hosts and dynvlan is on, and only then; a
// capture from before the marker (nil) asks for nothing.
func TestDot1XRebuildsHostapdForVLANs(t *testing.T) {
	for _, tc := range []struct {
		name    string
		vlan    *bool
		dyn     bool
		rebuild bool
	}{
		{"without VLAN parsing, dynvlan on", ptrBool(false), true, true},
		{"without VLAN parsing, dynvlan off", ptrBool(false), false, false},
		{"with VLAN parsing", ptrBool(true), true, false},
		{"a collect from before the marker", nil, true, false},
	} {
		r := dot1xRig(t, func(fr *FixtureRunner) {
			in := fr.l2Inst()
			v := "hostapd v2.11"
			in.Hostapd, in.HostapdVLAN = &v, tc.vlan
			fr.setL2Inst(in)
		})
		if _, err := r.push(rstp, r.ports(nil)); err != nil {
			t.Fatal(err)
		}
		dev := dot1xDevice(true)
		dev.Dot1X.DynVLAN = tc.dyn
		cmds, err := r.push(dev, r.ports(dot1xPortsOf))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(strings.Join(cmds, "\n"), hostapdBuildCommand); got != tc.rebuild {
			t.Errorf("%s: hostapd build %v, want %v", tc.name, got, tc.rebuild)
		}
		if d := r.conf().Dot1X; d == nil || d.DynVLAN != tc.dyn {
			t.Errorf("%s: l2d's dynvlan = %+v", tc.name, d)
		}
	}
	if !strings.Contains(hostapdHostSh(), "install -D -m 0644 $d/hostapd.vlan "+hostapdVLANMarker) || strings.Contains(buildHostapdScript, "CONFIG_NO_VLAN=y") ||
		!strings.Contains(buildHostapdScript, "/out/hostapd.vlan") {
		t.Error("the build installs hostapd with VLAN parsing and its marker")
	}
}

func ptrBool(b bool) *bool { return &b }
