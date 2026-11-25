package sonic

import (
	"slices"
	"strconv"
)

// A breakout cable's legs against SONiC's child ports (docs/drivers/breakout.md
// 16.16). SONiC names a split cage's children after its serdes lanes in
// ascending order (platform.json: Ethernet76 = lanes 109..112 split into
// Ethernet76..79, aliases Eth20/1..4). Which of those serdes lanes carries the
// module's lane 1 -- the leg printed 1 on a QSFP28-to-4xSFP28 cable -- is the
// board's routing, and no SONiC file states it: the Broadcom config's lane maps
// and polarity flips (th-seastone-dx010-config-flex-all.bcm) are a different
// permutation on every core, and a 100G link works under any lane order (the
// 100GBASE-R PCS reorders its lanes), so a working 100G cage proves nothing
// about it. Only a leg plugged in alone says which child it is.
//
// legsReversed lists, per platform (DEVICE_METADATA platform), the cages
// where the module's lane order runs opposite SONiC's: leg N is the cage's
// child n+1-N of n (four 25G legs: leg 1 = the fourth child; two 50G legs:
// leg 1 = the second). Every cage not listed keeps SONiC's order, which is
// the rule the driver had before and has not been contradicted there; it is
// not an observation either. A cage goes in only from a leg seen to link.
var legsReversed = map[string]map[int]bool{
	// DX010 cage 20, 2026-11-24 16:48:53 MST: the leg printed 1 linked as
	// Ethernet79 (lane 112, the fourth child), LLDP from the far end's
	// port; legs 2 to 4 are taken to mirror it (not yet seen).
	"x86_64-cel_seastone-r0": {20: true},
}

// legOrder returns a split cage's child ports (in SONiC's order, as
// cagePorts lists them) in leg order: the lane switch's port N is the
// returned slice's element N-1. A slice of one (an unsplit cage) is
// returned as it is.
func legOrder(platform string, cage int, names []string) []string {
	out := slices.Clone(names)
	if len(out) > 1 && legsReversed[platform][cage] {
		slices.Reverse(out)
	}
	return out
}

// legs is cagePorts in leg order (legOrder) on this switch's platform.
func (s *swState) legs(cage int) []string {
	return legOrder(s.meta["platform"], cage, s.cagePorts(cage))
}

// legAlias is the faceplate label of the cage's leg n ("Eth20/1"): the
// cage's label and the leg's number, whatever SONiC calls the child port
// that carries it. SONiC's own alias names its child port and is left as it
// is (a breakout writes it from platform.json again), so on a reversed cage
// `show interfaces status`'s Eth20/1 is leg 4: read it by EthernetN.
func legAlias(cageAlias string, n int, sonicAlias string) string {
	if cageAlias == "" {
		return sonicAlias
	}
	return cageAlias + "/" + strconv.Itoa(n)
}

// legLanes puts a split cage's lanes (built in SONiC's order) in leg order,
// numbers them 1..n and labels each by its leg (legAlias).
func legLanes(platform string, cage int, cageAlias string, lanes []cagePort) []cagePort {
	if len(lanes) < 2 {
		return lanes
	}
	byName := map[string]cagePort{}
	var names []string
	for _, l := range lanes {
		byName[l.Interfaces[0]] = l
		names = append(names, l.Interfaces[0])
	}
	out := make([]cagePort, 0, len(lanes))
	for i, name := range legOrder(platform, cage, names) {
		l := byName[name]
		l.Index = i + 1
		l.alias = legAlias(cageAlias, i+1, l.alias)
		out = append(out, l)
	}
	return out
}
