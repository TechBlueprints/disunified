package sonic

import (
	"fmt"
	"strings"
)

// l2dSTP: disunified-l2d runs spanning tree on the capture's switch (its
// installed config says so, and the image has no STP daemon of its own).
func (f *FixtureRunner) l2dSTP() bool {
	if _, ok := f.table("cfg_feature")["FEATURE|stp"]; ok {
		return false
	}
	in := f.l2Inst()
	return in.Conf != nil && in.Conf.STP.Enabled
}

// vlanMade: a VLAN orchagent makes is in the switch's default STP
// instance (every VLAN the capture had is in its own).
func (f *FixtureRunner) vlanMade(id string) {
	if f.stpDefault == nil {
		f.stpDefault = map[string]bool{}
	}
	f.stpDefault[id] = true
	f.writeVLANSTP()
}

// writeVLANSTP rewrites collect.py's asic_vlan_stp section from the VLANs
// CONFIG_DB has: each in its own instance but those l2d has not mapped yet.
// A capture from before the section gets one at its end.
func (f *FixtureRunner) writeVLANSTP() {
	if !strings.Contains(f.Fixture, "@@@ asic_vlan_stp\n") {
		i := strings.Index(f.Fixture, "@@@ end\n")
		if i < 0 {
			return
		}
		f.Fixture = f.Fixture[:i] + "@@@ asic_vlan_stp\n{}\n" + f.Fixture[i:]
	}
	t := table{}
	for k := range f.table("cfg_vlan") {
		n := strings.TrimPrefix(k, "VLAN|")
		stp := "own"
		if f.stpDefault[strings.TrimPrefix(n, "Vlan")] {
			stp = "default"
		}
		t[n] = map[string]string{"stp": stp}
	}
	f.setTable("asic_vlan_stp", t)
}

// memberJoined records a membership added while its VLAN is still in the
// default instance under l2d's spanning tree: it forwards in the chip on
// that port whatever mstpd holds (§11.44).
func (f *FixtureRunner) memberJoined(vid, port string) {
	if f.stpDefault[vid] && f.l2dSTP() {
		f.UnmappedJoins = append(f.UnmappedJoins, "Vlan"+vid+" "+port)
	}
}

// stpWaited is a stpMapWait line: l2d maps each VLAN within it, unless it
// maps nothing (then the wait times out and the batch stops). With l2d's
// spanning tree off the wait passes at once.
func (f *FixtureRunner) stpWaited(vids []string) error {
	if !f.l2dSTP() {
		return nil
	}
	var left []string
	for _, v := range vids {
		if f.stpDefault[v] && f.L2dMapsNothing {
			left = append(left, "Vlan"+v)
			continue
		}
		delete(f.stpDefault, v)
	}
	f.writeVLANSTP()
	if len(left) > 0 {
		return fmt.Errorf("exit status 1: %s not in a spanning-tree instance of its own in the chip after %d s", strings.Join(left, ", "), stpMapWaitLimit)
	}
	return nil
}

// STPMapWaitLines are the two lines a port batch starts with when it adds a
// member to the VLANs ids, none of which the chip holds in an STP instance
// of its own yet (stpMapWait): for the replays outside this package.
func STPMapWaitLines(ids ...int) []string {
	return []string{l2dNudge, stpMapWait(ids)}
}

// stpDownWaited is a stpDownWait line: l2d and orchagent settle a port that
// CONFIG_DB has down within it.
func (f *FixtureRunner) stpDownWaited(ports []string) error {
	for _, p := range ports {
		if f.l2dSTP() && f.table("cfg_port")["PORT|"+p]["admin_status"] == "up" {
			return fmt.Errorf("exit status 1: %s: shut, but its spanning-tree state has not settled after %d s", p, stpDownWaitLimit)
		}
	}
	return nil
}

// STPLeaveLines are the lines a breakout batch shuts the cage's up
// interfaces with and waits for their spanning-tree state (stpLeave): for
// the replays outside this package.
func STPLeaveLines(ports ...string) []string {
	var out []string
	for _, p := range ports {
		out = append(out, "sudo config interface shutdown "+p)
	}
	return append(out, "sudo "+stpDownWait(ports))
}
