package aristaeos

import (
	"strings"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// A lane a lane switch owns does not send this switch's LLDP
// (docs/drivers/breakout.md 16.19, 2026-11-28), as on sonic (its
// lldp_tx.go has the live case): EOS sends one chassis id on every
// interface, so a switch cabled to a lane reports this switch as its
// neighbour on that port, and the controller can take that port for this
// switch's uplink, which then reads down (PORT_DOWN) once the lane is
// unplugged. The lanes keep receiving (`lldp receive` stays on); their
// neighbours are what the lane switch reports.
//
// `no lldp transmit` on the interface, read back from the running config
// as that line (EOS 4.26.14M, captured on the empty test cage's lane
// 2026-11-28, lldp-transmit-20261128/: `show lldp` then lists the
// interface with txEnabled false); `lldp transmit`, the default, takes the
// line out. Every other Ethernet interface the plan writes runs the
// default, so a lane handed back (a detach, a join) sends again.

const (
	lldpTxOffLine = "no lldp transmit"
	lldpTxOnLine  = "lldp transmit"
)

// lldpTxOffFrom is the interfaces whose running config has `no lldp
// transmit`.
func lldpTxOffFrom(rc showRunningConfig) map[string]bool {
	out := map[string]bool{}
	for section, body := range rc.Cmds {
		name, ok := strings.CutPrefix(section, "interface ")
		if !ok || !strings.HasPrefix(name, "Ethernet") || body == nil {
			continue
		}
		if _, off := body.Cmds[lldpTxOffLine]; off {
			out[name] = true
		}
	}
	return out
}

// lldpTxCommands is, per interface of p, the command that brings its LLDP
// transmit to what it should be: off on an owned cage's lanes, on
// everywhere else. want records each written interface's new state (true
// = off).
func lldpTxCommands(p devicemodel.Port, owned bool, off map[string]bool) (cmds map[string][]string, want map[string]bool) {
	wantOff := owned && p.Lanes > 1
	for _, n := range laneNames(p) {
		if off[n] == wantOff {
			continue
		}
		if cmds == nil {
			cmds, want = map[string][]string{}, map[string]bool{}
		}
		if wantOff {
			cmds[n] = []string{lldpTxOffLine}
		} else {
			cmds[n] = []string{lldpTxOnLine}
		}
		want[n] = wantOff
	}
	return cmds, want
}

// markLLDPTx records the LLDP transmit a batch set (c.mu held), so a second
// apply before the next collect writes nothing.
func (c *Collector) markLLDPTx(written map[string]bool) {
	if len(written) == 0 {
		return
	}
	off := make(map[string]bool, len(c.lldpTxOff)+len(written))
	for k, v := range c.lldpTxOff {
		off[k] = v
	}
	for k, v := range written {
		if v {
			off[k] = true
		} else {
			delete(off, k)
		}
	}
	c.lldpTxOff = off
}
