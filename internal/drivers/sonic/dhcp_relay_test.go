package sonic

import (
	"context"
	"log"
	"os"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The image's DHCP trap and FEATURE|dhcp_relay (dhcp_relay.go,
// docs/drivers/sonic.md §11.42). Every capture before 2026-11-24 has the
// feature enabled, as the image ships it; on 2026-11-24 that trap took
// every client's DISCOVER on the DX010 to its CPU and nowhere else.

// rawRig is rig20261106 on the capture as taken (the feature enabled).
func rawRig(t *testing.T, path string, edits ...func(*FixtureRunner)) *controlRig {
	t.Helper()
	fr, err := NewRawFixtureRunner(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, edit := range edits {
		edit(fr)
	}
	var buf strings.Builder
	c := NewCollector(fr)
	c.Log = log.New(&buf, "", 0)
	c.Dial = ifaceAddr(t, fr.Fixture, "Vlan4094")
	if _, err := c.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &controlRig{t: t, c: c, fr: fr, log: &buf}
}

// l2dHoldsTheCopy: the switch's disunified-l2d is this build's, running,
// with the DHCP-rate detector in its config -- what the driver's own l2
// install leaves (CurrentL2d for the files; the config as l2Want.conf
// writes it). The capture's l2d predates the detector.
func l2dHoldsTheCopy(f *FixtureRunner) {
	f.CurrentL2d()
	in := f.l2Inst()
	if in.Conf == nil {
		in.Conf = &l2Conf{}
	}
	in.Service = "active"
	in.Conf.DHCPRate = l2DHCPRate{Enabled: true, Threshold: dhcpRateThreshold, Rate: dhcpRateCoPP}
	f.setL2Inst(in)
}

// relayDesired is the controller's relay network as
// system_cfg-dx010-l3-3-relay-isolated.txt pushes it: dui-l3-test on VLAN
// 3999 relaying to two servers, beside the Inter-VLAN routing transit.
func relayDesired(relays ...string) devicemodel.DeviceDesired {
	d := transitDesired()
	n := devicemodel.L3Interface{Name: "dui-l3-test", VLAN: 3999, Address: "198.18.3.1/24"}
	if len(relays) > 0 {
		n.DHCP = devicemodel.L3DHCP{Mode: "relay", Relays: relays}
	}
	d.L3Interfaces = append(d.L3Interfaces, n)
	return d
}

func (r *controlRig) applyDeviceOnce(d devicemodel.DeviceDesired) []string {
	r.t.Helper()
	ctx := context.Background()
	if _, err := r.c.Collect(ctx); err != nil {
		r.t.Fatal(err)
	}
	r.fr.Commands = nil
	if _, err := r.c.ApplyDevice(ctx, d); err != nil {
		r.t.Fatalf("apply: %v\n%s", err, strings.Join(r.fr.Commands, "\n"))
	}
	return r.fr.Commands
}

func (r *controlRig) relayFeature() string {
	return r.fr.table("cfg_feature")["FEATURE|dhcp_relay"]["state"]
}

// No VLAN relays: the feature goes off and is saved, the log says why, and
// a reconcile after it writes nothing. Turned on again by hand, it goes off
// again at the next reconcile.
func TestDHCPRelayFeatureOffWithoutARelay(t *testing.T) {
	for _, path := range []string{fixture20261106, fixtureL3} {
		r := rawRig(t, path)
		if r.relayFeature() != "enabled" {
			t.Fatalf("%s: the capture's dhcp_relay is %q, want the image's enabled", path, r.relayFeature())
		}
		d := devicemodel.DeviceDesired{L3Set: true}
		got := r.applyDeviceOnce(d)
		if !containsInOrder(got, "sudo config feature state dhcp_relay disabled", save) {
			t.Errorf("%s: wrote\n  %s", path, strings.Join(got, "\n  "))
		}
		if r.relayFeature() != "disabled" {
			t.Errorf("%s: dhcp_relay %q after the apply", path, r.relayFeature())
		}
		if s := r.log.String(); !strings.Contains(s, "dhcp_relay disabled: no VLAN relays DHCP through the switch") || !strings.Contains(s, "§11.42") {
			t.Errorf("%s: the reason was not logged:\n%s", path, s)
		}
		if got := r.applyDeviceOnce(d); len(got) != 0 {
			t.Errorf("%s: the next reconcile wrote %q", path, got)
		}
		if err := r.c.runBatch(context.Background(), []string{"sudo config feature state dhcp_relay enabled"}); err != nil {
			t.Fatal(err)
		}
		if got := r.applyDeviceOnce(d); !containsInOrder(got, "sudo config feature state dhcp_relay disabled", save) {
			t.Errorf("%s: a hand enable was left: %q", path, got)
		}
	}
}

// A relay with disunified-l2d holding the copy: the feature goes on first
// in the batch (the relay CLI restarts a service that is masked while it
// is off; the FixtureRunner fails the command then), the cost is logged,
// and the reconcile after it writes nothing. The relay removed, the
// feature goes with it, after the relay's own command.
func TestRelayTurnsTheFeatureOnFirst(t *testing.T) {
	r := rawRig(t, fixtureL3, l2dHoldsTheCopy)
	ctx := context.Background()
	// The capture's feature is on; this build turns it off first.
	if got := r.applyDeviceOnce(transitDesired()); !containsInOrder(got, "sudo config feature state dhcp_relay disabled", save) {
		t.Fatalf("the first reconcile wrote\n  %s", strings.Join(got, "\n  "))
	}
	got := r.applyDeviceOnce(relayDesired("192.0.2.2", "198.18.253.1"))
	if !containsInOrder(got,
		"sudo config feature state dhcp_relay enabled",
		"sudo config vlan dhcp_relay add 3999 192.0.2.2 198.18.253.1",
		save,
	) {
		t.Errorf("the relay wrote\n  %s", strings.Join(got, "\n  "))
	}
	if n := strings.Count(strings.Join(got, "\n"), "config feature state"); n != 1 {
		t.Errorf("the feature written %d times, want once:\n  %s", n, strings.Join(got, "\n  "))
	}
	if s := r.log.String(); !strings.Contains(s, "the L2 VLANs keep theirs forwarded only through disunified-l2d's copy") {
		t.Errorf("the cost was not logged:\n%s", s)
	}
	if got := r.applyDeviceOnce(relayDesired("192.0.2.2", "198.18.253.1")); len(got) != 0 {
		t.Errorf("the reconcile after the relay wrote %q", got)
	}
	got = r.applyDeviceOnce(relayDesired())
	if !containsInOrder(got,
		"sudo config vlan dhcp_relay del 3999 192.0.2.2 198.18.253.1",
		save,
		"sudo config feature state dhcp_relay disabled",
		save,
	) {
		t.Errorf("the relay removed wrote\n  %s", strings.Join(got, "\n  "))
	}
	if r.relayFeature() != "disabled" {
		t.Errorf("dhcp_relay %q with no relay left", r.relayFeature())
	}
	if _, err := r.c.Collect(ctx); err != nil {
		t.Fatal(err)
	}
}

// No copy held: the relay is not written, the feature stays off, and the
// reason is said -- one network without its relay rather than DHCP gone
// from every L2 VLAN. Each reason dhcpCopy gives is one a capture can
// show.
func TestRelayWithoutTheCopyIsRefused(t *testing.T) {
	cases := []struct {
		name  string
		edit  func(*FixtureRunner)
		setup func(*Collector)
		why   string
	}{
		{"the capture's own l2d (no detector)", func(f *FixtureRunner) { f.CurrentL2d() }, nil, "disunified-l2d's DHCP-rate detector is off"},
		{"an older l2d", func(f *FixtureRunner) {
			l2dHoldsTheCopy(f)
			in := f.l2Inst()
			in.Files[l2dPath] = sha("an older l2d.py")
			f.setL2Inst(in)
		}, nil, "the switch's disunified-l2d is not this build's"},
		{"l2d stopped", func(f *FixtureRunner) {
			l2dHoldsTheCopy(f)
			in := f.l2Inst()
			in.Service = "inactive"
			f.setL2Inst(in)
		}, nil, "disunified-l2d is not running"},
		{"options.l2d off", l2dHoldsTheCopy, func(c *Collector) { c.L2 = false }, "disunified-l2d is off for this device"},
		{"asynchronous orchagent", func(f *FixtureRunner) {
			l2dHoldsTheCopy(f)
			if err := f.update("metadata", func(tb table) error {
				delete(tb["DEVICE_METADATA|localhost"], "synchronous_mode")
				return nil
			}); err != nil {
				panic(err)
			}
		}, nil, "orchagent does not run synchronously"},
	}
	for _, tc := range cases {
		r := rawRig(t, fixtureL3, tc.edit)
		if tc.setup != nil {
			tc.setup(r.c)
		}
		if why := r.c.dhcpCopy(r.c.state); !strings.HasPrefix(why, tc.why) {
			t.Errorf("%s: dhcpCopy %q, want %q", tc.name, why, tc.why)
		}
		r.applyDeviceOnce(transitDesired())
		got := r.applyDeviceOnce(relayDesired("192.0.2.2", "198.18.253.1"))
		if j := strings.Join(got, "\n"); strings.Contains(j, "dhcp_relay") {
			t.Errorf("%s: wrote\n  %s", tc.name, strings.Join(got, "\n  "))
		}
		if r.relayFeature() != "disabled" {
			t.Errorf("%s: dhcp_relay %q", tc.name, r.relayFeature())
		}
		if s := r.log.String(); !strings.Contains(s, "DHCP relay on VLAN 3999: not written: "+tc.why) {
			t.Errorf("%s: the refusal was not logged:\n%s", tc.name, s)
		}
	}
}

// The FixtureRunner's model of the relay CLI with the feature off: the
// VLAN row is written and the command fails (the plugin's systemctl start
// of the masked unit).
func TestRelayCLIFailsWhileTheFeatureIsOff(t *testing.T) {
	r := rig20261106(t, fixtureL3)
	if err := r.c.runBatch(context.Background(), []string{"sudo config vlan add 3999", "sudo config vlan dhcp_relay add 3999 192.0.2.2"}); err == nil || !strings.Contains(err.Error(), "masked") {
		t.Errorf("the relay CLI with dhcp_relay disabled: %v", err)
	}
	if got := r.fr.table("cfg_vlan")["VLAN|Vlan3999"]["dhcp_servers@"]; got != "192.0.2.2" {
		t.Errorf("the VLAN row reads %q, want the server written before the restart failed", got)
	}
}

// The DX010 read after the hand fix (2026-11-24): what the design above
// stands on, held to the capture.
func TestDHCPTrapCaptureOf20261124(t *testing.T) {
	b, err := os.ReadFile("../../../docs/fixtures/sonic-igmp-202511.20261116-6c8eb1cf7/dhcp-trap-20261124.txt")
	if err != nil {
		t.Fatal(err)
	}
	sec := sections(string(b))
	asic := sec["ASIC_DB HOSTIF_TRAP (type, action, group)"]
	for _, want := range []string{
		// The image's own copy traps: this SAI takes SAI_PACKET_ACTION_COPY
		// on a hostif trap, and the chip goes on forwarding ARP.
		"SAI_HOSTIF_TRAP_TYPE_ARP_REQUEST SAI_PACKET_ACTION_COPY",
		"SAI_HOSTIF_TRAP_TYPE_ARP_RESPONSE SAI_PACKET_ACTION_COPY",
		"SAI_HOSTIF_TRAP_TYPE_IPV6_NEIGHBOR_DISCOVERY SAI_PACKET_ACTION_COPY",
	} {
		if !strings.Contains(asic, want) {
			t.Errorf("ASIC_DB lacks %q", want)
		}
	}
	// The feature off: no DHCP trap in the chip, though l2d's row still
	// names its group (coppmgr gates the row by the feature of its name).
	if strings.Contains(asic, "TRAP_TYPE_DHCP") {
		t.Errorf("a DHCP trap in ASIC_DB with the feature off:\n%s", asic)
	}
	if !strings.Contains(sec["STATE_DB COPP_TRAP_TABLE / COPP_GROUP_TABLE"], "COPP_TRAP_TABLE|dhcp {'hw_status': 'not-installed'}") {
		t.Error("STATE_DB does not report the DHCP trap not-installed")
	}
	if !strings.Contains(sec["CONFIG_DB COPP_GROUP / COPP_TRAP rows"], "COPP_TRAP|dhcp_relay {'trap_group': 'queue3_group1', 'trap_ids': 'dhcp,dhcpv6'}") {
		t.Error("CONFIG_DB's dhcp_relay row is not the earlier l2d's")
	}
	if !strings.Contains(sec["CONFIG_DB FEATURE|dhcp_relay"], "'state': 'disabled'") {
		t.Error("the feature is not disabled in the capture")
	}
	// The relay CLI's restart then fails (fixture_l3.go relayWrite).
	if !strings.HasPrefix(sec["systemctl is-enabled / is-active dhcp_relay"], "masked\n") {
		t.Errorf("the relay unit: %q", sec["systemctl is-enabled / is-active dhcp_relay"])
	}
	// dhcpCopy's synchronous condition holds on the DX010.
	if strings.TrimSpace(sec["CONFIG_DB DEVICE_METADATA|localhost synchronous_mode"]) != "enable" {
		t.Error("synchronous_mode is not enable")
	}
	// The kernel bridge drops a copied broadcast (and ARP), not a copied
	// unicast: DHCP's unicast replies are bridged a second time under a copy
	// trap, as the image's copied unicast ND already is (§11.42).
	fwd := sec["ebtables -L FORWARD"]
	if !strings.Contains(fwd, "-d Multicast -j DROP") || !strings.Contains(fwd, "-p ARP -j DROP") || strings.Contains(fwd, "IPv4") {
		t.Errorf("ebtables FORWARD:\n%s", fwd)
	}
}

// A relay server that is not an address never reaches the root batch; the
// ones beside it do.
func TestDHCPRelayServerMustBeAnAddress(t *testing.T) {
	r := rawRig(t, fixture20261106)
	l2dHoldsTheCopy(r.fr)
	got := strings.Join(r.applyDeviceOnce(relayDesired("192.0.2.10", "$(id)")), "\n")
	if !strings.Contains(got, "config vlan dhcp_relay add 3999 192.0.2.10") || strings.Contains(got, "$(id)") {
		t.Errorf("wrote\n%s", got)
	}
	if s := r.log.String(); !strings.Contains(s, `DHCP relay server "$(id)" is not an IP address; left out`) {
		t.Errorf("the refused server was not logged:\n%s", s)
	}
}
