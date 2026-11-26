package informloop

import (
	"regexp"
	"strconv"
	"testing"
)

// The lane switch's port layout changed on 2026-11-25 (docs/drivers/breakout.md
// 16.17): the cable moved from port 5 to port 1 and lane N from port N to
// N+1. Every lane-switch push recorded before then numbers the ports the old
// way, and the controller pushes the same content under the new numbers once
// the stored overrides have moved with their lanes (as they were moved on the
// DX010's lane switches). lanePorts renumbers a recorded push, the system_cfg
// text or the JSON body holding it, from the old layout to the new: the keys
// switch.port.N.* and switch.vlan.K.port.N.*, and a controller-default name
// "Port N". Nothing else in a lane-switch push names a port.
var (
	lanePortKey  = regexp.MustCompile(`switch\.port\.(\d+)\.`)
	laneVLANKey  = regexp.MustCompile(`(switch\.vlan\.\d+\.port\.)(\d+)\.`)
	lanePortName = regexp.MustCompile(`(\.name=Port )(\d+)`)
)

func newLanePort(n int) int {
	switch {
	case n == 5:
		return 1
	case n >= 1 && n <= 4:
		return n + 1
	}
	return n
}

func lanePorts(s string) string {
	num := func(d string) string {
		n, _ := strconv.Atoi(d)
		return strconv.Itoa(newLanePort(n))
	}
	s = lanePortKey.ReplaceAllStringFunc(s, func(m string) string {
		return "switch.port." + num(lanePortKey.FindStringSubmatch(m)[1]) + "."
	})
	s = laneVLANKey.ReplaceAllStringFunc(s, func(m string) string {
		g := laneVLANKey.FindStringSubmatch(m)
		return g[1] + num(g[2]) + "."
	})
	return lanePortName.ReplaceAllStringFunc(s, func(m string) string {
		g := lanePortName.FindStringSubmatch(m)
		return g[1] + num(g[2])
	})
}

func TestLanePorts(t *testing.T) {
	in := "switch.port.5.name=Eth2\nswitch.port.1.lag=1\nswitch.vlan.12.port.4.mode=untagged\nswitch.port.3.name=Port 3\nswitch.port.5.name=Port 5\n"
	want := "switch.port.1.name=Eth2\nswitch.port.2.lag=1\nswitch.vlan.12.port.5.mode=untagged\nswitch.port.4.name=Port 4\nswitch.port.1.name=Port 1\n"
	if got := lanePorts(in); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}
