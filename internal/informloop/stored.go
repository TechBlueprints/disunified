package informloop

import (
	"fmt"
	"maps"
	"sort"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The push stored in device.json is the controller's config for the ports
// as they were when it was applied. A restart applies it again before the
// controller's next push (a device that lost its config while the bridge was
// down gets it back), which is right only while each port has the occupant
// the push was written for. A build that renumbered a lane switch's ports
// (the cable from port 5 to port 1, lane N from port N to N+1) re-applied
// its stored push in the old numbering at the start: lanes left their
// aggregate, and on the Arista the shifted names were written as lane
// descriptions and read back into the controller's port names by the naming
// step (docs/drivers/breakout.md 16.17). So the loop records the layout a
// push was applied under (State.AppliedLayout: portIdentities at each apply
// and reconcile) and, at the start, holds the stored push from every port
// whose identity differs from it, until the controller's next push replaces
// it (16.20).
//
// The fresh-port withholding (layout.go) is not this: it holds the
// controller's config, any push, from a port the controller has not been
// told about, until a push matches the port's live state. This hold is on
// the stored push alone, and the controller's next push goes through the
// usual way, fresh ports and the first-push hold included.

// seedStoredHold compares the startup snapshot with the layout the stored
// push was applied under: State.AppliedLayout, or, for a state file written
// before it existed, the previous run's layout record (layout.json's ports,
// which every reconcile of that run had applied the push under). Ports
// only: a power device's outlets keep their numbers.
func (l *Loop) seedStoredHold(start *devicemodel.Snapshot) {
	if start == nil || l.cfg.Controller == nil {
		return
	}
	ver, _, applied := l.session.Applied()
	if pver, _, ok := l.session.Pending(); ok {
		ver, l.storedPendingVer = pver, pver
	} else if !applied {
		return
	}
	under, source := l.session.AppliedLayout(), "device.json"
	if under == nil {
		under, source = l.layoutByPort, LayoutFile
	}
	if len(under) == 0 {
		return
	}
	l.storedUnder = under
	var held []string
	for idx, id := range portIdentities(start) {
		if id == "" || under[idx] == id {
			continue
		}
		if l.storedHeld == nil {
			l.storedHeld = map[int]string{}
		}
		l.storedHeld[idx] = id
		held = append(held, fmt.Sprintf("%d(%s, was %s)", idx, id, orNone(under[idx])))
	}
	if len(held) == 0 {
		return
	}
	sort.Strings(held)
	l.cfg.Logger.Printf("[%s] port layout differs from the one the stored push (system_cfg %s) was applied under (%s): it is not written to ports %v until the controller's next push replaces it", l.desc.MAC, ver, source, held)
}

func orNone(s string) string {
	if s == "" {
		return "no port"
	}
	return s
}

// withholdStoredPorts drops the held ports from a desired state planned
// from the stored push. A port whose occupant is back to the one the push
// was applied under leaves the hold. Without a Planner too: the push's
// config for a held port was written for another occupant, whether or not
// it would change anything.
func (l *Loop) withholdStoredPorts(desired []devicemodel.PortDesired) []devicemodel.PortDesired {
	if len(l.storedHeld) == 0 {
		return desired
	}
	if snap := l.session.Snapshot(); snap != nil {
		now := portIdentities(snap)
		var back []string
		for idx := range l.storedHeld {
			if id := now[idx]; id != "" && id == l.storedUnder[idx] {
				delete(l.storedHeld, idx)
				back = append(back, fmt.Sprintf("%d(%s)", idx, id))
			}
		}
		if len(back) > 0 {
			sort.Strings(back)
			l.cfg.Logger.Printf("[%s] ports %v have the occupant the stored push was applied under again: written from it as before", l.desc.MAC, back)
		}
	}
	out := desired[:0:0]
	for _, d := range desired {
		if _, held := l.storedHeld[d.Index]; !held {
			out = append(out, d)
		}
	}
	return out
}

// releaseStoredHold ends the hold: a push the controller sent in this run
// has been applied, and its config is for the ports as they are.
func (l *Loop) releaseStoredHold(ver string) {
	if len(l.storedHeld) == 0 {
		return
	}
	var ports []int
	for idx := range l.storedHeld {
		ports = append(ports, idx)
	}
	sort.Ints(ports)
	l.storedHeld = nil
	l.cfg.Logger.Printf("[%s] system_cfg %s replaces the stored push: ports %v follow the controller again", l.desc.MAC, ver, ports)
}

// noteAppliedLayout records the layout the applied push was just applied or
// reconciled under (persisted only on change). A held port keeps the
// identity it was applied under, so a restart before the controller's next
// push holds it again.
func (l *Loop) noteAppliedLayout() {
	snap := l.session.Snapshot()
	if snap == nil {
		return
	}
	layout := portIdentities(snap)
	if len(l.storedHeld) > 0 {
		layout = maps.Clone(layout)
		for idx := range l.storedHeld {
			if id, ok := l.storedUnder[idx]; ok {
				layout[idx] = id
			} else {
				delete(layout, idx)
			}
		}
	}
	if err := l.session.SetAppliedLayout(layout); err != nil {
		l.cfg.Logger.Printf("[%s] persist state: %v", l.desc.MAC, err)
	}
}
