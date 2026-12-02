package sonic

// 802.1X's closed ports and the hold VLAN (docs/drivers/sonic.md §11.26.15).
//
// Until 2026-12-01 a closed port was closed by its learn mode alone
// (learn_mode drop, §11.26.3): what the host sends was dropped, but the
// port stayed a member of its configured VLANs, so the chip flooded their
// broadcast, multicast and unknown unicast out of it. While the device's
// 802.1X is on, a port in a closing method is now an untagged member of the
// hold VLAN in CONFIG_DB, and of nothing else: a VLAN with no address, no
// uplink and no member that forwards a frame (every closed port drops its
// host's unknown sources), so nothing reaches the host from the first
// push, across an l2d stop and across a reboot. The VLANs the controller
// gives the port go to disunified-l2d in l2.json (dot1x.vlans), and l2d
// moves an admitted port into them at run time (APPL_DB and the kernel
// bridge, never CONFIG_DB), through a transient tagged member of the
// anchor VLAN that keeps the port's bridge port and its STP ports (the
// VS run of 2026-12-01: an untagged member's removal resets the PVID, and
// a port left in no VLAN loses its bridge port).

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// heldVLANs is what the controller gives a port 802.1X holds closed, in
// SONiC ids (UniFi's VLAN 1 is the native stand-in): l2d's dot1x.vlans.
type heldVLANs struct {
	Untagged int   `json:"untagged,omitempty"`
	Tagged   []int `json:"tagged,omitempty"`
}

// dot1xHold is the hold and anchor VLANs while they are in use: the
// options name them, the device's 802.1X is on with a server, and l2d can
// run the authenticator (Capabilities' rule). Called with c.mu held.
func (c *Collector) dot1xHold() (int, int) {
	st := c.state
	if c.Dot1XHoldVLAN == 0 || !c.l2.dot1xOn || st == nil || st.stpFeature || !c.L2 || !st.l2.canDot1X() {
		return 0, 0
	}
	return c.Dot1XHoldVLAN, c.Dot1XAnchorVLAN
}

// held: 802.1X holds the interface closed in the hold VLAN -- a closing
// method on a switched port that is no aggregate member. A lane's method
// is its cage's, from the device's last port push.
func (pl *plan) held(d devicemodel.PortDesired, iface string) bool {
	if pl.hold == 0 || d.Routed || d.LAG > 0 || pl.sim.lagOf(iface) != "" {
		return false
	}
	if pl.laneCage > 0 {
		return devicemodel.Dot1XMode(pl.laneModes[iface]).Closed()
	}
	return d.Dot1X.Closed()
}

// syncHeld puts the interface in the hold VLAN alone and records the
// VLANs the controller gives it for l2d. A push that leaves the port's
// VLANs as they are (none named) records what it carries, unless that is
// the hold VLAN already (the record then stays as it was).
func (pl *plan) syncHeld(idx int, iface string, d devicemodel.PortDesired) {
	if want, ok := pl.wantVLANs(idx, d); ok {
		pl.dot1xVLANs[iface] = heldOf(want)
	} else if have := pl.sim.members[iface]; len(have) > 0 && !pl.inHold(iface) {
		pl.dot1xVLANs[iface] = heldOf(have)
	}
	pl.syncWant(idx, iface, false, map[int]bool{pl.hold: false})
}

// inHold: the interface is an untagged member of the hold VLAN and of
// nothing else.
func (pl *plan) inHold(iface string) bool {
	have := pl.sim.members[iface]
	tagged, ok := have[pl.hold]
	return len(have) == 1 && ok && !tagged
}

// inHoldOf: the interface is an untagged member of the configured hold
// VLAN alone (options.dot1x_hold_vlan, which stays set while 802.1X is
// off) and h names where it goes back to.
func (pl *plan) inHoldOf(iface string, h heldVLANs) bool {
	have := pl.sim.members[iface]
	tagged, ok := have[pl.optHold]
	return pl.optHold > 0 && len(have) == 1 && ok && !tagged && (h.Untagged > 0 || len(h.Tagged) > 0)
}

// want is the membership h names, as syncWant takes it.
func (h heldVLANs) want() map[int]bool {
	out := map[int]bool{}
	if h.Untagged > 0 {
		out[h.Untagged] = false
	}
	for _, id := range h.Tagged {
		out[id] = true
	}
	return out
}

func heldOf(m map[int]bool) heldVLANs {
	var h heldVLANs
	for id, tagged := range m {
		if tagged {
			h.Tagged = append(h.Tagged, id)
		} else {
			h.Untagged = id
		}
	}
	sort.Ints(h.Tagged)
	return h
}

// commitDot1XVLANs keeps what a plan recorded for l2d, for every interface
// it planned the VLANs of: the device's plan its unowned cages', a lane
// plan its lanes'. An interface the plan did not hold loses its record.
func (c *Collector) commitDot1XVLANs(pl *plan) {
	if pl == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.dot1xVLANs == nil {
		c.dot1xVLANs = map[string]heldVLANs{}
	}
	for idx, p := range pl.ports {
		if pl.laneCage == 0 && pl.owned[idx] {
			continue // the lanes' record is the lane plan's
		}
		for _, n := range lanesOf(p) {
			if h, ok := pl.dot1xVLANs[n]; ok {
				c.dot1xVLANs[n] = h
			} else if !pl.inHold(n) {
				delete(c.dot1xVLANs, n)
			}
		}
	}
}

// ensureDot1XVLANs creates the hold and the anchor VLANs (no member, no
// address) before a port batch that needs them, as EnsureVLANs creates
// the controller's: a port joins only a VLAN that exists, and l2d maps it
// into its own STP instance before the member joins (§11.44; the batch's
// stpMapWait). Called with the apply lock held.
func (c *Collector) ensureDot1XVLANs(ctx context.Context, desired []devicemodel.PortDesired) error {
	c.mu.Lock()
	hold, anchor := c.dot1xHold()
	st := c.state
	closing := false
	for _, m := range c.l2.dot1x {
		closing = closing || devicemodel.Dot1XMode(m).Closed()
	}
	c.mu.Unlock()
	for _, d := range desired {
		closing = closing || d.Dot1X.Closed()
	}
	if hold == 0 || st == nil || !closing {
		return nil
	}
	var missing []int
	for _, id := range []int{anchor, hold} {
		if !st.vlans[id] {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Ints(missing)
	add := "sudo config vlan add " + strconv.Itoa(missing[0])
	if len(missing) > 1 {
		add = "sudo config vlan add -m " + joinInts(missing)
	}
	c.Log.Printf("sonic: creating 802.1X's hold and anchor VLANs %v (docs/drivers/sonic.md §11.26.15)", missing)
	if err := c.runBatch(ctx, []string{add, "sudo config save -y"}); err != nil {
		return fmt.Errorf("sonic create 802.1X vlans %v: %w", missing, err)
	}
	c.mu.Lock()
	if c.state == st {
		next := st.clone()
		for _, id := range missing {
			next.vlans[id] = true
		}
		c.state = next
	}
	c.mu.Unlock()
	return nil
}

// dot1xReservedIn: the first of the reserved VLANs a VLAN list names while
// they are in use (EnsureVLANs refuses such a list as it refuses
// native_vlan's); 0 = none. Called with c.mu held.
func (c *Collector) dot1xReservedIn(ids []int) int {
	hold, anchor := c.dot1xHold()
	if hold == 0 {
		return 0
	}
	for _, id := range ids {
		if id == hold || id == anchor {
			return id
		}
	}
	return 0
}

// dot1xHeldView is the collect as the controller should read it: an
// interface l2d's config holds (dot1x.vlans) whose CONFIG_DB membership is
// the hold VLAN alone reads as the VLANs the controller gave it, and the
// two reserved VLANs are not in the switch's VLAN list. The tables are
// copied, never changed in place (the plan's state reads them as they are).
func dot1xHeldView(db map[string]table, conf *l2Conf) map[string]table {
	if conf == nil || conf.Dot1X == nil || conf.Dot1X.HoldVLAN == 0 {
		return db
	}
	d := conf.Dot1X
	hold := "Vlan" + strconv.Itoa(d.HoldVLAN)
	view := make(map[string]table, len(db))
	for k, v := range db {
		view[k] = v
	}
	members := table{}
	byIf := map[string][]string{}
	for k, f := range db["cfg_vlan_member"] {
		members[k] = f
		if parts := strings.Split(k, "|"); len(parts) == 3 {
			byIf[parts[2]] = append(byIf[parts[2]], k)
		}
	}
	for iface, h := range d.VLANs {
		keys := byIf[iface]
		if len(keys) != 1 || keys[0] != "VLAN_MEMBER|"+hold+"|"+iface || members[keys[0]]["tagging_mode"] != "untagged" {
			continue
		}
		delete(members, keys[0])
		if h.Untagged > 0 {
			members[fmt.Sprintf("VLAN_MEMBER|Vlan%d|%s", h.Untagged, iface)] = map[string]string{"tagging_mode": "untagged"}
		}
		for _, id := range h.Tagged {
			members[fmt.Sprintf("VLAN_MEMBER|Vlan%d|%s", id, iface)] = map[string]string{"tagging_mode": "tagged"}
		}
	}
	view["cfg_vlan_member"] = members
	vlans := table{}
	for k, f := range db["cfg_vlan"] {
		if k != "VLAN|"+hold && k != "VLAN|Vlan"+strconv.Itoa(d.AnchorVLAN) {
			vlans[k] = f
		}
	}
	view["cfg_vlan"] = vlans
	return view
}
