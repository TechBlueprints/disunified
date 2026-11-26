package sonic

import (
	"math"
	"strings"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// A cage split and joined by what is plugged into it, with speed on Auto
// (docs/drivers/breakout.md 16.18, Clint 2026-11-25: build both).
//
//   - A whole cage whose module runs both whole and split (a 100G AOC, ACC
//     or SR4 code, a CR4-coded breakout DAC: the EEPROM cannot say breakout),
//     with no link, and light on some of its lanes but not all for litHold,
//     is split to the module's split layout: a straight cable with a far end
//     lights all four lanes (and links); a breakout with one leg plugged in
//     lights that leg's lane alone. A module without per-lane receive power
//     (a passive DAC) never qualifies.
//   - A split cage with no module for emptyHold (sfputil's presence says the
//     cage is empty, and xcvrd has no record of it) is joined to its whole
//     mode: "if you want to really forget it unplug it" (Clint, 2026-11-17).
//     The joined cage then retires its lane switch (§16.13). Without a
//     presence reading nothing is joined.
//
// Both are the driver's own writes (plan.own), never in a controller-only
// plan, and only on a cage whose controller speed is Auto.

const (
	litHold   = 2 * time.Minute
	emptyHold = 5 * time.Minute
	// A lane is lit above litDBm and dark below darkDBm; between, the cage
	// is not judged. The 2026-11-25 AOC's own RxPowerLowAlarm is -14.0 dBm;
	// its unlit lanes read about -20, an absent far end on a DAC-less
	// module -inf.
	litDBm  = -14.0
	darkDBm = -18.0
)

// autoState is what the collector keeps between collects for these rules.
type autoState struct {
	litSince   map[int]time.Time // cage -> first collect seen partly lit
	emptySince map[int]time.Time // cage -> first presence reading seen empty
	split      map[int]laneCfg   // cages due a split, to this layout
	join       map[int]bool      // cages due a join
}

// partlyLit: some lanes lit, the others dark, none in between.
func partlyLit(rx []float64) bool {
	if len(rx) < 2 {
		return false
	}
	lit, dark := 0, 0
	for _, v := range rx {
		switch {
		case v > litDBm:
			lit++
		case v < darkDBm || math.IsInf(v, -1):
			dark++
		default:
			return false
		}
	}
	return lit > 0 && dark > 0
}

// splitLayout is the module's split layout when it runs whole and split.
func splitLayout(media string) (laneCfg, bool) {
	runs, ok := moduleRuns(media)
	if !ok {
		return laneCfg{}, false
	}
	whole, split := false, laneCfg{}
	for _, r := range runs {
		if r.ports == 1 {
			whole = true
		} else if split.ports == 0 {
			split = r
		}
	}
	return split, whole && split.ports > 1
}

// autoLayouts updates the rules' state from this collect's ports. present
// is sfputil's presence by interface (nil when it was never read). Called
// with c.mu held.
func (c *Collector) autoLayouts(ports []cagePort, present map[string]bool, now time.Time) {
	a := &c.auto
	if a.litSince == nil {
		a.litSince, a.emptySince = map[int]time.Time{}, map[int]time.Time{}
	}
	a.split, a.join = map[int]laneCfg{}, map[int]bool{}
	for _, p := range ports {
		idx := p.Index
		whole := len(p.lanes) < 2
		if l, ok := c.litCage(p, whole); ok {
			if _, seen := a.litSince[idx]; !seen {
				a.litSince[idx] = now
				c.Log.Printf("sonic: port %d: the module (%s) has light on some lanes only and no link: a breakout with a leg plugged in; split to %dx%dG on Auto if it stays so for %s", idx, p.Optic.MediaType, l.ports, l.speed/1000, litHold)
			}
			if now.Sub(a.litSince[idx]) >= litHold {
				a.split[idx] = l
			}
		} else {
			delete(a.litSince, idx)
		}
		empty := false
		if !whole && p.Optic == nil && !p.Up && len(p.Interfaces) > 0 && present != nil {
			if in, ok := present[p.Interfaces[0]]; ok && !in {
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

func (c *Collector) litCage(p cagePort, whole bool) (laneCfg, bool) {
	if !whole || p.Up || p.Optic == nil || !partlyLit(p.Optic.RxPowerLanesDBm) {
		return laneCfg{}, false
	}
	return splitLayout(p.Optic.MediaType)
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
	if l, due := pl.autoSplit[p.Index]; due && len(lanes) == 1 {
		pl.note("port %d: a breakout with only some legs lit (module %s): split to %dx%dG", d.Index, opticName(p), l.ports, l.speed/1000)
		pl.breakoutSpeed(p, d, l, parent, pp, pl.addOwn)
		return true
	}
	if pl.autoJoin[p.Index] && len(lanes) > 1 {
		for _, m := range pp.modes() {
			if m.ports == 1 {
				pl.note("port %d: split and empty for %s: joined to %s", d.Index, emptyHold, m.name)
				pl.breakoutSpeed(p, d, laneCfg{ports: 1, speed: m.def}, parent, pp, pl.addOwn)
				return true
			}
		}
	}
	return false
}

func opticName(p devicemodel.Port) string {
	if p.Optic == nil {
		return ""
	}
	return p.Optic.MediaType
}
