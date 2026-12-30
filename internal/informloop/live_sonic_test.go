package informloop

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/TechBlueprints/disunified/internal/device"
	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/TechBlueprints/disunified/internal/drivers/sonic"
	"github.com/TechBlueprints/disunified/internal/sshrun"
	"github.com/jamesbraid/unifi-emu/inform"
	"golang.org/x/crypto/ssh"
)

// The controller's recorded pushes applied to a live SONiC lab guest, by the
// loop and the driver the bridge runs, with no controller and no adoption
// (docs/drivers/sonic.md §11.51). Skipped unless DUI_SONIC_LIVE names an
// output directory. It rewrites the switch's whole configuration: for a
// virtual switch only. It runs on the guest itself, as the login user, as
// the on-switch bridge does:
//
//	GOOS=linux GOARCH=amd64 go test -c -o live.test ./internal/informloop
//	(copy it to <dir>/internal/informloop/ and docs/fixtures/controller-*
//	to <dir>/docs/fixtures/ on the guest; stop disunified there)
//	cd <dir>/internal/informloop && DUI_SONIC_LIVE=/tmp/live \
//	  ./live.test -test.run TestLiveSonicWrites -test.v -test.timeout 3h
//
// DUI_SONIC_LIVE_STEPS is a regexp of step names (default: all). Each step
// leaves <n>-<name>.json (the commands with their errors, the log, what the
// next reconcile wrote, orchagent's errors), .config.json (CONFIG_DB),
// .asic.txt (ASIC_DB's objects by type) and .collect.txt. A step fails when
// its push is not applied, or when the reconcile after it still writes.

type liveCmd struct {
	Command string `json:"command"`
	Stdin   string `json:"stdin,omitempty"`
	Millis  int64  `json:"ms"`
	Err     string `json:"err,omitempty"`
	Out     string `json:"out,omitempty"` // its last 600 bytes
}

type liveRunner struct {
	sshrun.Local
	mu      sync.Mutex
	cmds    []liveCmd
	collect string
	help    strings.Builder // the config --help texts Start reads, as a fixture's config-help.txt
}

func (r *liveRunner) Run(ctx context.Context, command, stdin string) (string, error) {
	t0 := time.Now()
	out, err := r.Local.Run(ctx, command, stdin)
	r.mu.Lock()
	defer r.mu.Unlock()
	if command == "python3 -" && err == nil {
		r.collect = out
		return out, nil
	}
	if strings.HasSuffix(command, "disunified-sfp-read") {
		return out, err // the driver's own read of the cages, on a timer; a guest has none
	}
	c := liveCmd{Command: command, Stdin: stdin, Millis: time.Since(t0).Milliseconds()}
	if h, ok := strings.CutPrefix(command, "sudo "); ok && strings.HasSuffix(h, "--help") {
		fmt.Fprintf(&r.help, "@@@ %s\n%s", h, out)
	}
	c.Out = out[max(0, len(out)-600):]
	if len(c.Stdin) > 20000 { // l2d and its units, installed whole
		c.Stdin = fmt.Sprintf("<%d bytes, sha256 %x>", len(stdin), sha256.Sum256([]byte(stdin)))
	}
	if err != nil {
		c.Err = err.Error()
	}
	r.cmds = append(r.cmds, c)
	return out, err
}

func (r *liveRunner) take() []liveCmd {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.cmds
	r.cmds = nil
	return c
}

type liveStep struct {
	name string
	text string                        // the push's system_cfg
	run  func(*sonic.Collector) error  // or a call of the driver's own
	pre  func(*sonic.Collector, *Loop) // before the push
	want string                        // "refused": the push must not apply
}

type liveResult struct {
	Step      string    `json:"step"`
	Applied   bool      `json:"applied"`
	Err       string    `json:"err,omitempty"`
	Commands  []liveCmd `json:"commands"`
	Reconcile []liveCmd `json:"reconcile"` // the first reconcile after it
	Again     []liveCmd `json:"again"`     // the second: must be empty
	Log       string    `json:"log"`
	Syslog    string    `json:"syslog"`
}

func liveKey(n int) string {
	seed := sha256.Sum256([]byte(fmt.Sprintf("disunified lab key %d", n)))
	pub, err := ssh.NewPublicKey(ed25519.NewKeyFromSeed(seed[:]).Public())
	if err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(pub.Marshal())
}

var liveKeyRe = regexp.MustCompile(`(?m)^sshd\.auth\.key\.(\d+)\.(value|type)=.*$`)

// liveText puts real (lab) keys and secrets where a fixture's were scrubbed.
func liveText(s string) string {
	s = liveKeyRe.ReplaceAllStringFunc(s, func(l string) string {
		m := liveKeyRe.FindStringSubmatch(l)
		var n int
		fmt.Sscan(m[1], &n)
		if m[2] == "type" {
			return "sshd.auth.key." + m[1] + ".type=ssh-ed25519"
		}
		return "sshd.auth.key." + m[1] + ".value=" + liveKey(n)
	})
	return strings.ReplaceAll(s, "<secret>", "lab-secret")
}

// liveSet replaces or adds system_cfg lines ("key=value").
func liveSet(text string, lines ...string) string {
	for _, l := range lines {
		k, _, _ := strings.Cut(l, "=")
		re := regexp.MustCompile(`(?m)^` + regexp.QuoteMeta(k) + `=.*$`)
		if re.MatchString(text) {
			text = re.ReplaceAllLiteralString(text, l)
		} else {
			text = strings.TrimRight(text, "\n") + "\n" + l + "\n"
		}
	}
	return text
}

func liveLines(text string, prefixes ...string) []string {
	var out []string
	for _, l := range strings.Split(text, "\n") {
		for _, p := range prefixes {
			if strings.HasPrefix(l, p) {
				out = append(out, l)
			}
		}
	}
	return out
}

func livePush(t *testing.T, file string, i int) string {
	t.Helper()
	recs := loadReplies(t, file)
	var p struct {
		SystemCfg string `json:"system_cfg"`
	}
	if err := json.Unmarshal(recs[i].Payload, &p); err != nil || p.SystemCfg == "" {
		t.Fatalf("%s record %d carries no system_cfg (%v)", file, i, err)
	}
	return p.SystemCfg
}

func liveSteps(t *testing.T) []liveStep {
	p := func(f string) string { return readECSPush(t, "system_cfg-dx010-"+f+".txt") }
	p11 := func(f string) string { return read11(t, "system_cfg-dx010-"+f+".txt") }
	lab := func(i int) string { return livePush(t, "replies-sonic.ndjson", i) }
	base := p("portfeat-0-baseline")
	var s []liveStep
	add := func(name, text string) { s = append(s, liveStep{name: name, text: text}) }

	// device-wide settings
	add("device-baseline", base)
	add("device-hostname-tz", liveSet(base, "resolv.host.1.name=lab-switch", "system.timezone=EST5EDT,M3.2.0,M11.1.0", "locale.timezone=EST5EDT,M3.2.0,M11.1.0"))
	add("device-ntp-syslog", liveSet(base, "ntpclient.1.server=192.0.2.40", "syslog.remote.ip=192.0.2.41", "syslog.remote.port=1514"))
	add("device-snmp-on", liveSet(base, liveLines(readSystemCfg(t, "system_cfg-snmp-community.txt"), "switch.snmp.")...))
	add("device-stp-priority", liveSet(base, "switch.stp.priority=4096"))
	add("device-stp-off", liveSet(base, "switch.stp.status=disabled"))
	add("device-back", base)

	// ports, VLANs, aggregate, mirror, storm control, jumbo, address
	for _, r := range []struct {
		i    int
		name string
	}{{95, "ports-lab-baseline"}, {99, "ports-off-and-named"}, {101, "ports-allow-all"}, {102, "ports-block-all"}, {103, "ports-tagged-set"},
		{104, "ports-aggregate"}, {108, "ports-mirror-with-aggregate"}, {112, "ports-speed-fec-storm"}, {114, "ports-mirror-off"},
		{121, "ports-aggregate-off"}, {126, "ports-jumbo"}, {128, "ports-allow-all-to-default"}, {145, "address-move"}, {181, "address-move-back"}} {
		add(r.name, lab(r.i))
	}
	s = append(s, liveStep{name: "address-undone", want: "refused",
		text: liveSet(lab(181), "netconf.1.ip=192.0.2.202"),
		pre:  func(c *sonic.Collector, _ *Loop) { c.ProbeAddr = "127.0.0.1:1" }})
	add("ports-40g-fec-cl74", p("fec-cl74"))
	add("ports-storm-rate", p("storm-rate"))
	add("ports-mirror", p("mirror"))
	add("ports-back", base)

	// isolation, MAC filter, egress limit, LLDP-MED, voice VLAN, router port
	add("portfeat-set", p("portfeat-1-set"))
	add("portfeat-30-off", p("portfeat-2-port30-off"))
	add("portfeat-31-off", p("portfeat-3-port31-off"))
	add("portfeat-voice", p("portfeat-4-voice"))
	add("portfeat-voice-off", p("portfeat-5-voice-off"))
	add("portfeat-mrouter", p("portfeat-6-mrouter"))

	// IGMP snooping
	add("igmp-push", p("igmp"))
	add("igmp-querier-timers", liveSet(p("igmp"), "switch.vlan.1.igmp_maxresponse=5", "switch.vlan.1.igmp_groupmembership=130", "switch.vlan.1.igmp_fastleave=true"))
	add("igmp-off", liveSet(p("igmp"), "switch.vlan.1.igmp_snooping=false"))
	add("igmp-back", base)

	// the three ACL tables, the ACL mirror, a client block
	guard := append(liveLines(readECSPush(t, "system_cfg-ecs-dhcp-snoop.txt"), "switch.dhcp_"), liveLines(readECSPush(t, "system_cfg-ecs-acl.txt"), "switch.acl.")...)
	add("acl-guard-ip-mac", strings.TrimRight(p("held"), "\n")+"\n"+strings.Join(guard, "\n")+"\n")
	add("acl-ip", p("acl"))
	add("acl-aggregate", p("aggregate-acl"))
	add("acl-mac", p("mac-acl"))
	add("acl-mirror-add", p11("acl-mirror-1-add"))
	add("acl-mirror-edit", p11("acl-mirror-2-edit"))
	add("acl-mirror-removed", p11("acl-mirror-3-removed"))
	add("acl-off", base)

	// routing
	for _, f := range []string{"l3-1-dhcp-server", "l3-2-routes", "l3-3-relay-isolated", "l3-4-none", "l3-5-off",
		"fixedip-1-network", "fixedip-2-one", "fixedip-3-two",
		"routed-1-port", "routed-2-removed", "routed-3-aggregate",
		"bgp-1-enabled", "bgp-2-disabled", "bgp-3-changed", "bgp-4-removed",
		"ospf-1-defaults", "ospf-2-md5", "ospf-3-plaintext", "ospf-4-passive-stub", "ospf-5-nssa", "ospf-6-removed"} {
		add("route-"+f, p(f))
	}
	add("route-agg-net11", p11("routed-agg-1-aggregate"))
	add("route-agg-net11-off", p11("routed-agg-2-removed"))
	add("route-off", base)

	// breakout and join, alone, under an ACL table, and with port features
	for _, f := range []string{"brk-0-baseline", "brk-1-4x25g", "brk-2-lanes-10g", "brk-5-lanes-1g", "brk-3-2x50g", "brk-4-join", "brk-acl-0-rule", "brk-acl-1-split", "brk-acl-2-join"} {
		add("breakout-"+f, p(f))
	}
	for i := 6; i <= 8; i++ {
		add(fmt.Sprintf("breakout-secured-%d", i), livePush(t, "controller-11.0.99/replies-dx010-cage26-breakout-secured.ndjson", i))
	}
	add("breakout-off", base)

	// 802.1X
	for _, f := range []string{"dot1x-1-enabled", "dot1x-2-port31-credentials", "dot1x-3-port30-multi", "dot1x-4-port29-mac", "dot1x-5-port28-unauth", "dot1x-7-external", "dot1x-8-off"} {
		add(f, p11(f))
	}
	for _, i := range []int{3, 6, 8, 10} {
		add(fmt.Sprintf("dot1x-dynvlan-%d", i), livePush(t, "controller-11.0.104/replies-stub-dot1x-dynvlan.ndjson", i))
	}
	add("dot1x-off", base)

	ctx := context.Background()
	s = append(s,
		liveStep{name: "direct-ipv6-on", run: func(c *sonic.Collector) error { _, err := c.ApplyManagementIPv6(ctx, true); return err }},
		liveStep{name: "direct-ipv6-off", run: func(c *sonic.Collector) error { _, err := c.ApplyManagementIPv6(ctx, false); return err }},
		liveStep{name: "direct-recover-port", run: func(c *sonic.Collector) error { return c.RecoverPort(ctx, 12) }},
		liveStep{name: "direct-locate", run: func(c *sonic.Collector) error {
			if err := c.SetLocate(ctx, true); err != nil {
				return err
			}
			time.Sleep(3 * time.Second)
			return c.SetLocate(ctx, false)
		}})
	add("final-baseline", base)
	return s
}

func liveOut(command string) string {
	out, err := (&sshrun.Local{}).Run(context.Background(), command, "")
	if err != nil {
		return out + "\nERROR " + err.Error()
	}
	return out
}

func TestLiveSonicWrites(t *testing.T) {
	dir := os.Getenv("DUI_SONIC_LIVE")
	if dir == "" {
		t.Skip("DUI_SONIC_LIVE is not set (a lab guest's output directory)")
	}
	if !strings.Contains(liveOut("sonic-db-cli CONFIG_DB hget 'DEVICE_METADATA|localhost' platform"), "kvm") {
		t.Fatal("this is not a virtual switch; the run rewrites its whole configuration")
	}
	if err := os.MkdirAll(filepath.Join(dir, "state"), 0o755); err != nil {
		t.Fatal(err)
	}
	pick := regexp.MustCompile(os.Getenv("DUI_SONIC_LIVE_STEPS"))
	ctx := context.Background()
	run := &liveRunner{}
	var buf syncBuf
	logger := log.New(&buf, "", 0)
	coll := sonic.NewCollector(run) // as Driver.Open builds it for transport local
	coll.Log = logger
	coll.L2, coll.IGMP = true, true
	coll.StateDir = filepath.Join(dir, "state")
	coll.Dial = "192.0.2.1"
	coll.Redial = func(string) sshrun.Runner { return run }
	coll.ProbeAddr = "127.0.0.1:22"
	coll.Probe = func(ctx context.Context, addr, from string) error {
		c, err := (&net.Dialer{Timeout: 5 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(from)}}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return err
		}
		return c.Close()
	}
	coll.Resolve = func(string) (string, error) { return "192.0.2.123", nil } // a lab guest has no DNS
	snap, err := coll.Start(ctx)
	if err != nil {
		t.Fatalf("%v\n%s", err, buf.String())
	}
	start, _ := json.MarshalIndent(map[string]any{"caps": coll.Capabilities(), "commands": run.take(), "log": buf.String(), "snapshot": snap}, "", " ")
	_ = os.WriteFile(filepath.Join(dir, "start.json"), start, 0o644)
	_ = os.WriteFile(filepath.Join(dir, "config-help.txt"), []byte(run.help.String()), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "start.collect.txt"), []byte(run.collect), 0o644)
	defaults := map[int][]string{}
	for _, p := range snap.Ports {
		defaults[p.Index] = append([]string{fmt.Sprintf("Port %d", p.Index), fmt.Sprintf("QSFP28 %d", p.Index)}, coll.DefaultPortNames(p)...)
	}
	sess := device.NewSession(inform.Descriptor{MAC: snap.System.MAC}, "http://192.0.2.1:8080/inform",
		device.State{Adopted: true, Key: "0123456789abcdef0123456789abcdef"}, nil, time.Now())
	l, err := New(inform.Descriptor{MAC: snap.System.MAC}, sess, Config{Logger: logger, Collector: coll, Controller: coll, AddressController: coll,
		CollectTimeout: time.Minute, AllowInitialChanges: true, DefaultPortNames: defaults,
		ControlIGMP: true, ControlNTP: true, ControlSyslog: true, ControlHostname: true, ControlSSHKeys: true, ControlSNMP: true})
	if err != nil {
		t.Fatal(err)
	}
	var _ devicemodel.AddressController = coll

	mark := func() string {
		return strings.TrimSpace(liveOut("sudo stat -c %s /var/log/syslog"))
	}
	for i, st := range liveSteps(t) {
		if !pick.MatchString(st.name) {
			continue
		}
		t.Run(st.name, func(t *testing.T) {
			at, logAt := mark(), len(buf.String())
			res := liveResult{Step: st.name}
			probe := coll.ProbeAddr
			if st.pre != nil {
				st.pre(coll, l)
			}
			if st.run != nil {
				if err := st.run(coll); err != nil {
					res.Err = err.Error()
				}
				res.Applied = res.Err == ""
			} else {
				ver := fmt.Sprintf("%016x", i+1)
				body, _ := json.Marshal(map[string]string{"_type": "setparam", "system_cfg": liveText(st.text), "mgmt_cfg": "cfgversion=" + ver + "\n"})
				sess.Apply(time.Now(), body)
				l.applyPending(ctx)
				got, _, _ := sess.Applied()
				res.Applied = got == ver
			}
			res.Commands = run.take()
			coll.ProbeAddr = probe
			time.Sleep(5 * time.Second)
			if st.want != "refused" { // a refused address is asked again every cycle
				l.collect(ctx)
				l.reconcile(ctx)
				res.Reconcile = run.take()
				time.Sleep(3 * time.Second)
				l.collect(ctx)
				l.reconcile(ctx)
				res.Again = run.take()
			}
			res.Log = buf.String()[logAt:]
			res.Syslog = liveOut("sudo tail -c +$((" + at + "+1)) /var/log/syslog | grep -aE ' (ERR|CRIT|ALERT|EMERG) ' | cut -c1-400 | head -n 200; true")
			name := filepath.Join(dir, fmt.Sprintf("%02d-%s", i, st.name))
			b, _ := json.MarshalIndent(res, "", " ")
			_ = os.WriteFile(name+".json", b, 0o644)
			_ = os.WriteFile(name+".collect.txt", []byte(run.collect), 0o644)
			_ = os.WriteFile(name+".config.json", []byte(liveOut("sonic-db-dump -n CONFIG_DB -y")), 0o644)
			_ = os.WriteFile(name+".asic.txt", []byte(liveOut("sonic-db-cli ASIC_DB keys 'ASIC_STATE:*' | cut -d: -f2 | sort | uniq -c; docker exec swss pgrep -x orchagent")), 0o644)
			for _, c := range append(append(append([]liveCmd{}, res.Commands...), res.Reconcile...), res.Again...) {
				if c.Err != "" {
					t.Errorf("%s: %s", c.Command, c.Err)
				}
			}
			if res.Err != "" {
				t.Error(res.Err)
			}
			if res.Applied == (st.want == "refused") && st.want != "refused" {
				t.Error("the push was not applied")
			}
			if len(res.Again) != 0 {
				t.Errorf("the second reconcile still ran %d commands", len(res.Again))
			}
		})
	}
}
