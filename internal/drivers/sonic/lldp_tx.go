package sonic

import (
	"fmt"
	"sort"
)

// A lane a lane switch owns does not send this switch's LLDP
// (docs/drivers/breakout.md 16.19, 2026-11-28). lldpd has one chassis id
// for every interface (eth0's MAC, the switch's own), so each lane
// announced the switch itself. A switch cabled to a lane then reports this
// switch as its neighbour on that port, and when that switch is this one's
// own upstream the controller takes that port as this switch's uplink:
// with the lane unplugged again, this switch showed offline (PORT_DOWN on
// the stale port) while every inform was answered, until the next
// provision of the device (DX010, 2026-11-25: cage 20's leg 4 in the
// gateway's SFP28 1 for ten minutes, offline for 47).
//
// The lanes keep receiving: their neighbours are what the lane switch
// reports. Every other interface lldpd manages runs lldpd's default,
// rx-and-tx, so a lane handed back (a detach, a join) sends again.
//
// lldpd forgets the setting on an lldp container restart and for an
// interface a breakout makes; the read (collect.py lldp_status) shows it,
// and the next reconcile writes it again. Until then the lane sends.

const (
	lldpTxDefault = "rx-and-tx"
	lldpTxLane    = "rx-only"
)

func lldpStatusSet(iface, status string) string {
	return fmt.Sprintf("docker exec lldp lldpcli configure ports %s lldp status %s", iface, status)
}

// lldpTransmit plans the device's LLDP status per interface: receive only
// on an owned cage's lanes, the default everywhere else. A write the
// controller did not ask for (addOwn), never planned for the first-push
// hold, and only on an interface lldpd lists.
func (pl *plan) lldpTransmit() {
	if pl.laneCage != 0 || pl.controllerOnly || !pl.sim.pf.lldpKnown {
		return
	}
	idxs := make([]int, 0, len(pl.ports))
	for idx := range pl.ports {
		idxs = append(idxs, idx)
	}
	sort.Ints(idxs)
	for _, idx := range idxs {
		want := lldpTxDefault
		if pl.owned[idx] {
			want = lldpTxLane
		}
		for _, ln := range lanesOf(pl.ports[idx]) {
			have, ok := pl.sim.pf.lldpTx[ln]
			if !ok || have == want {
				continue
			}
			iface, w := ln, want
			pl.addOwn(idx, lldpStatusSet(iface, w), func(s *swState) { s.pf.lldpTx[iface] = w })
		}
	}
}
