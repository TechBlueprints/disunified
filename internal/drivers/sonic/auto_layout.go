package sonic

import (
	"strconv"
	"strings"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// A cage split and joined by what is plugged into it, with speed on Auto
// (docs/drivers/breakout.md 16.18; Clint 2026-11-25: "Build both", and on
// a first build that went by light: "the dac should report what modes it
// supports").
//
//   - A whole cage, no link, whose module says in SFF-8636 byte 113 (bits
//     6-4, the far-end implementation) that it is a cable with four far
//     ends of one channel each, or two of two channels, is split to that
//     many ports. A breakout AOC or DAC carries the same compliance code as
//     a straight cable ("100G AOC or 25GAUI C2M AOC", "100GBASE-CR4"): this
//     byte is where it says breakout. xcvrd does not store it, nor does
//     sfputil's summary print it: the driver reads it from the EEPROM's
//     lower page 0 (`sfputil show eeprom-hexdump -n 0`), once per module.
//   - A split cage with no link, no module record, and sfputil's presence
//     saying its cage is empty for emptyHold is joined to its whole mode:
//     "if you want to really forget it unplug it" (Clint, 2026-11-17). The
//     joined cage then retires its lane switch (§16.13). Without a presence
//     reading nothing is joined.
//
// Both are the driver's own writes (plan.own), never in a controller-only
// plan, and only on a cage whose controller speed is Auto.

const emptyHold = 5 * time.Minute

// SFF-8636 byte 113 bits 6-4 (Table 6-x "Far End Implementation").
const (
	farEnd4x1 = 4 // 4 far ends with 1 channel implemented in each (1x4 breakout)
	farEnd2x2 = 5 // 2 far ends with 2 channels implemented in each (2x2 breakout)
)

// farEndPorts is the port count a byte-113 value asks for, 0 for none.
func farEndPorts(b byte) int {
	switch (b >> 4) & 0x07 {
	case farEnd4x1:
		return 4
	case farEnd2x2:
		return 2
	}
	return 0
}

// parseFarEnd reads byte 113 (0x71) from sfputil's hexdump line of offset
// 0x70: "00000070 00 40 00 ...".
func parseFarEnd(body string) (byte, bool) {
	f := strings.Fields(body)
	for i, w := range f {
		if w == "00000070" && i+2 < len(f) {
			v, err := strconv.ParseUint(f[i+2], 16, 8)
			return byte(v), err == nil
		}
	}
	return 0, false
}

// farEndCandidates lists, by first interface, the whole cages with a module
// record whose byte 113 has not been read for that module (its serial); one
// whose read failed again only when the sfputil read is due anyway. Called
// with c.mu held.
func (c *Collector) farEndCandidates(cfg, xcvr table, due bool) map[string]string {
	byIndex := map[int][]string{}
	for name, f := range cfg.byName("|") {
		if idx := atoi(f["index"]); idx > 0 {
			byIndex[idx] = append(byIndex[idx], name)
		}
	}
	have := xcvr.byName("|")
	out := map[string]string{}
	for _, names := range byIndex {
		if len(names) != 1 {
			continue
		}
		n := names[0]
		rec := have[n]
		if len(rec) == 0 {
			rec = c.sfp.reads[n]
		}
		if len(rec) == 0 {
			continue
		}
		serial := strings.TrimSpace(rec["serial"])
		if r, ok := c.sfp.farEnd[n]; ok && r.serial == serial && (r.ok || !due) {
			continue
		}
		out[n] = serial
	}
	return out
}

// autoState is what the collector keeps between collects for these rules.
type autoState struct {
	emptySince map[int]time.Time // cage -> first presence reading seen empty
	split      map[int]int       // cages due a split, to this many ports
	join       map[int]bool      // cages due a join
}

// autoLayouts updates the rules' state from this collect's ports. present
// is sfputil's presence by interface (nil when it was never read). Called
// with c.mu held.
func (c *Collector) autoLayouts(ports []cagePort, present map[string]bool, now time.Time) {
	a := &c.auto
	if a.emptySince == nil {
		a.emptySince = map[int]time.Time{}
	}
	a.split, a.join = map[int]int{}, map[int]bool{}
	for _, p := range ports {
		idx := p.Index
		whole := len(p.lanes) < 2
		if len(p.Interfaces) == 0 {
			continue
		}
		first := p.Interfaces[0]
		if whole && !p.Up && p.Optic != nil {
			if r, ok := c.sfp.farEnd[first]; ok && r.ok && r.serial == p.Optic.Serial {
				if n := farEndPorts(r.code); n > 1 {
					if _, was := a.split[idx]; !was && !c.warned["farend split "+first+r.serial] {
						c.warned["farend split "+first+r.serial] = true
						c.Log.Printf("sonic: port %d (%s): the module (%s %s) is a breakout cable with %d far ends (SFF-8636 byte 113 = 0x%02x): split to %d ports on Auto", idx, first, p.Optic.Vendor, p.Optic.Part, n, r.code, n)
					}
					a.split[idx] = n
				}
			}
		}
		empty := false
		if !whole && p.Optic == nil && !p.Up && present != nil {
			if in, ok := present[first]; ok && !in {
				empty = true
			}
		}
		if empty {
			if _, seen := a.emptySince[idx]; !seen {
				a.emptySince[idx] = now
				c.Log.Printf("sonic: port %d is split and empty: joined on Auto if it stays empty for %s", idx, emptyHold)
			}
			if now.Sub(a.emptySince[idx]) >= emptyHold {
				a.join[idx] = true
			}
		} else {
			delete(a.emptySince, idx)
		}
	}
}

// parsePresence reads `sfputil show presence`: "<interface> Present" or
// "<interface> Not present" per line.
func parsePresence(body string) map[string]bool {
	out := map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		f := strings.Fields(line)
		if len(f) < 2 || !strings.HasPrefix(f[0], "Ethernet") {
			continue
		}
		out[f[0]] = f[1] == "Present"
	}
	return out
}

// autoSpeed is speed's Auto for these rules: the split or join due on the
// cage, written as the driver's own. It reports whether it decided.
func (pl *plan) autoSpeed(p devicemodel.Port, d devicemodel.PortDesired, lanes []string) bool {
	if pl.controllerOnly {
		return false
	}
	parent, pp, ok := pl.sim.platformCage(p.Index)
	if !ok || len(pp.BreakoutModes) == 0 {
		return false
	}
	want := 0
	switch {
	case pl.autoSplit[p.Index] > 1 && len(lanes) == 1:
		want = pl.autoSplit[p.Index]
	case pl.autoJoin[p.Index] && len(lanes) > 1:
		want = 1
	default:
		return false
	}
	var mode *brkMode
	for _, m := range pp.modes() {
		if m.ports == want {
			mm := m
			mode = &mm
			break
		}
	}
	if mode == nil {
		pl.note("port %d: the cable asks for %d ports, and no breakout mode of the cage has that many; not split", d.Index, want)
		return true
	}
	if want == 1 {
		pl.note("port %d: split and empty for %s: joined to %s", d.Index, emptyHold, mode.name)
	} else {
		pl.note("port %d: a breakout cable (%d far ends): split to %s", d.Index, want, mode.name)
	}
	pl.breakoutSpeed(p, d, laneCfg{ports: want, speed: mode.def}, parent, pp, pl.addOwn)
	return true
}
