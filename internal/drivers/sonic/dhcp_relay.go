package sonic

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// The image's DHCP trap and the dhcp_relay feature (docs/drivers/sonic.md
// §11.42).
//
// While FEATURE|dhcp_relay is enabled, coppmgr installs the image's
// COPP_TRAP|dhcp_relay (copp_cfg.json: trap_ids dhcp,dhcpv6; and with it
// trap_action trap) for the whole switch. The chip does not forward a
// trapped frame, and the image's ebtables `FORWARD -d Multicast -j DROP`
// keeps the kernel bridge from flooding the copy the CPU got, so a client's
// broadcast DISCOVER ends at the CPU on every VLAN: on 2026-11-24, the first
// day the DX010 carried a LAN, no client got a lease through it until the
// feature was disabled by hand.
//
// So the driver keeps the feature off unless a VLAN relays DHCP through the
// switch, and turns it on only while disunified-l2d holds the DHCP trap as a
// copy in its own CoPP group (l2d.py DhcpRate): coppmgr installs a
// COPP_TRAP row that says always_enabled whatever its feature's state, and
// that row's trap_ids replace the image's, so the chip forwards every DHCP
// frame and the CPU still gets one -- for the relay, a routed network's DHCP
// server and the DHCP-rate count. Without that copy no relay is written:
// one network without its relay is a smaller failure than DHCP gone from
// every L2 VLAN on the switch.

// dhcpRelayFeature is the FEATURE row (and coppmgr's trap key of the same
// name).
const dhcpRelayFeature = "dhcp_relay"

// dhcpCopy says why disunified-l2d does not hold DHCP as a copy on this
// switch ("" = it does): this build's l2d.py runs as the service with the
// DHCP-rate detector on, and orchagent runs synchronously, so a SAI that
// refuses the copy trap is an error orchagent logs (the trap is then not
// installed and DHCP is forwarded), not the end of syncd.
func (c *Collector) dhcpCopy(st *swState) string {
	in := st.l2
	switch {
	case st.stpFeature:
		return "the image runs its own STP daemon, so disunified-l2d does not run"
	case !c.L2:
		return "disunified-l2d is off for this device (options.l2d: off)"
	case !in.present:
		return "the collector reported no disunified-l2d state"
	case in.Service != "active":
		return "disunified-l2d is not running"
	case in.Files[l2dPath] != sha(l2dScript):
		return "the switch's disunified-l2d is not this build's"
	case in.Conf == nil || !in.Conf.DHCPRate.Enabled:
		return "disunified-l2d's DHCP-rate detector is off"
	case st.meta["synchronous_mode"] != "enable":
		return "orchagent does not run synchronously (DEVICE_METADATA synchronous_mode), so a refused trap would stop syncd"
	}
	return ""
}

// relayVLANs: the VLANs whose CONFIG_DB row names DHCP relay servers, the
// driver's or anyone's.
func (s *swState) relayVLANs() []int {
	var ids []int
	for id, servers := range s.vlanRelay {
		if len(servers) > 0 {
			ids = append(ids, id)
		}
	}
	sort.Ints(ids)
	return ids
}

func vlanList(ids []int) string {
	s := make([]string, len(ids))
	for i, id := range ids {
		s[i] = strconv.Itoa(id)
	}
	return strings.Join(s, ", ")
}

// relayFeatureCost is what the feature costs the switch's other VLANs,
// said whenever the driver turns it on.
const relayFeatureCost = "while it is on, the image traps DHCP on every VLAN; the L2 VLANs keep theirs forwarded only through disunified-l2d's copy of that trap (docs/drivers/sonic.md §11.42)"

// relayFeatureHarm is why the driver turns it off.
const relayFeatureHarm = "while it is on, the image traps DHCP on every VLAN and the switch forwards no client's DISCOVER (docs/drivers/sonic.md §11.42)"

// applyDHCPRelayFeature holds FEATURE|dhcp_relay where the switch's relays
// and disunified-l2d's copy trap say it belongs, every reconcile: off
// unless a VLAN relays and the copy is held. planL3 turns it on itself
// before a relay command (the relay CLI restarts the dhcp_relay service,
// which is masked while the feature is off); this runs after it, so a relay
// the batch removed takes the feature with it.
func (c *Collector) applyDHCPRelayFeature(ctx context.Context) (int, error) {
	c.mu.Lock()
	st := c.state
	c.mu.Unlock()
	if st == nil || st.dhcpRelay == "" {
		return 0, nil
	}
	relays := st.relayVLANs()
	why := c.dhcpCopy(st)
	if st.dhcpRelay == "always_enabled" {
		if why != "" {
			c.warnOnce("dhcp relay always", "sonic: FEATURE|dhcp_relay is always_enabled, which the driver cannot turn off, and %s: %s", why, relayFeatureHarm)
		}
		return 0, nil
	}
	want := len(relays) > 0 && why == ""
	if len(relays) > 0 && why != "" {
		c.warnOnce("dhcp relay held "+why, "sonic: DHCP relay on VLAN %s is configured but not run: %s, and %s", vlanList(relays), why, relayFeatureHarm)
	}
	if want == (st.dhcpRelay == "enabled") {
		return 0, nil
	}
	state := "disabled"
	if want {
		state = "enabled"
		c.Log.Printf("sonic apply dhcp relay: DHCP relay on VLAN %s: dhcp_relay enabled; %s", vlanList(relays), relayFeatureCost)
	} else {
		reason := "no VLAN relays DHCP through the switch"
		if len(relays) > 0 {
			reason = "the relay on VLAN " + vlanList(relays) + " is not run"
		}
		c.Log.Printf("sonic apply dhcp relay: dhcp_relay disabled: %s, and %s", reason, relayFeatureHarm)
	}
	if err := c.runBatch(ctx, []string{"sudo config feature state " + dhcpRelayFeature + " " + state, "sudo config save -y"}); err != nil {
		return 0, fmt.Errorf("sonic apply dhcp relay: %w", err)
	}
	c.mu.Lock()
	if c.state == st {
		sim := st.clone()
		sim.dhcpRelay = state
		c.state = sim
	}
	c.mu.Unlock()
	return 1, nil
}
