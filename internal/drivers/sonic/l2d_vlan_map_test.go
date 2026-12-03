package sonic

import (
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// A VLAN in the switch's default STP instance forwards on every port,
// whatever mstpd holds (docs/drivers/sonic.md §11.44). testdata/
// l2d_vlan_map.py runs l2d over the DX010's captured STP tables with
// orchagent and the chip modelled in simulated time, and reports how long
// the chip forwarded a VLAN on a port mstpd held blocking (OPEN) and how
// long it blocked one mstpd forwarded (CLOSED).
func runL2dVlanMap(t *testing.T, scenario string) string {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	out, err := exec.Command(py, "-I", filepath.Join("testdata", "l2d_vlan_map.py"), "l2d.py", stpVlan3001Capture, scenario, t.TempDir()).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return string(out)
}

var vlanMapLine = regexp.MustCompile(`(?m)^(MAPPED|OPEN|CLOSED|WAIT) (.*?) ?([0-9.]+)$`)

// vlanMapTimes: "OPEN 3002 Ethernet112" -> seconds, and so on.
func vlanMapTimes(out string) map[string]float64 {
	m := map[string]float64{}
	for _, g := range vlanMapLine.FindAllStringSubmatch(out, -1) {
		v, _ := strconv.ParseFloat(g[3], 64)
		m[strings.TrimSpace(g[1]+" "+g[2])] = v
	}
	return m
}

func noOpen(t *testing.T, out string) {
	t.Helper()
	if strings.Contains(out, "\nOPEN ") || strings.HasPrefix(out, "OPEN ") {
		t.Errorf("the chip forwarded a VLAN on a port mstpd held blocking:\n%s", out)
	}
}

// At a boot (and a swss restart) orchagent has made the VLANs and their
// members before l2d turns spanning tree on, and the first link comes up
// 4.73 s after that at the soonest (the 202511 boots). l2d mapped them only
// after a 6 s settle, so a port linked meanwhile forwarded every VLAN
// (1.3 s here; 2.0-2.7 s on the DX010's boots). Now they are mapped at the
// first pass, before any link.
func TestL2dMapsVLANsAtBoot(t *testing.T) {
	out := runL2dVlanMap(t, "boot")
	noOpen(t, out)
	m := vlanMapTimes(out)
	for _, k := range []string{"MAPPED 4094", "MAPPED 3001"} {
		if v, ok := m[k]; !ok || v > 0.5 {
			t.Errorf("%s: %v (%v), want at the first pass\n%s", k, v, ok, out)
		}
	}
	if _, ok := m["CLOSED 4094 PortChannel1"]; ok {
		t.Errorf("the uplink was blocked in the chip while mstpd forwarded it:\n%s", out)
	}
}

// StpOrch takes no state for 15 s (the 2026-11-18 swss restart: "ASIC holds
// 0 STP ports, expected 232"). l2d waited 10 s per VLAN and pass for the
// states and left the VLAN in the default instance meanwhile; it now maps
// every VLAN after one MAP_WAIT, and a port without its state blocks in it
// until the state lands -- the uplink too (CLOSED: the cost of the closed
// side, which the 2026-11-18 restart did not pay: no link came up before
// the states).
func TestL2dMapsVLANsWhenStatesAreLate(t *testing.T) {
	out := runL2dVlanMap(t, "late")
	noOpen(t, out)
	m := vlanMapTimes(out)
	for _, k := range []string{"MAPPED 4094", "MAPPED 3001"} {
		if v, ok := m[k]; !ok || v > 2.5 {
			t.Errorf("%s: %v (%v), want after one MAP_WAIT\n%s", k, v, ok, out)
		}
	}
	if !strings.Contains(out, "LOG Vlan4094 in STP instance 4094 (31 ports), the chip holding 0 of 62 STP ports: those ports block in it until their states land\n") {
		t.Errorf("no warning for a VLAN mapped ahead of its states:\n%s", out)
	}
}

// A VLAN made on a running switch and given members at once, as the
// driver's batches did: l2d maps it at its next pass, up to SYNC seconds
// later, and the chip forwards it on the blocking cage until then (1.7 s
// here, the worst phase). In the driver's order (l2d nudged, the mapping
// waited for in ASIC_DB, then the members) nothing forwards.
func TestNewVLANWindowClosesInTheDriversOrder(t *testing.T) {
	old := vlanMapTimes(runL2dVlanMap(t, "runtime-old"))
	if v := old["OPEN 3002 Ethernet112"]; v < 1.0 {
		t.Errorf("the model lost the window it is for: Vlan3002 open on the cage %.2f s", v)
	}
	out := runL2dVlanMap(t, "runtime-new")
	noOpen(t, out)
	m := vlanMapTimes(out)
	if v, ok := m["WAIT"]; !ok || v > 0.5 {
		t.Errorf("the driver waited %.2f s (%v) for the mapping\n%s", v, ok, out)
	}
	if v, ok := m["MAPPED 3002"]; !ok || v > 0.5 {
		t.Errorf("Vlan3002 mapped at %.2f s (%v)\n%s", v, ok, out)
	}
}

// The holding instance (§11.45, an image with the kit's sonic-swss 0006 and
// the hold row): orchagent makes each VLAN in an instance with no STP port.
// At a boot no member sits in the default instance at any moment, l2d maps
// from the holding instance at its first pass as from the default one, and
// it does not take the holding instance for an orphan to remove.
func TestL2dHoldAtBoot(t *testing.T) {
	out := runL2dVlanMap(t, "boot-hold")
	noOpen(t, out)
	m := vlanMapTimes(out)
	for _, k := range []string{"MAPPED 4094", "MAPPED 3001"} {
		if v, ok := m[k]; !ok || v > 0.5 {
			t.Errorf("%s: %v (%v), want at the first pass\n%s", k, v, ok, out)
		}
	}
	if strings.Contains(out, "\nDEFAULT ") {
		t.Errorf("a member sat in the default instance with the hold on:\n%s", out)
	}
	if strings.Contains(out, "no VLAN uses") {
		t.Errorf("l2d took the holding instance for an orphan:\n%s", out)
	}
}

// The 2026-12-03 first boot: l2d is not there until the bridge installs it
// (240 s); the links come up at 4.73 s. Without the hold the chip forwards
// the VLAN on the blocking cage the whole time; with it nothing forwards
// (the uplink is CLOSED: the cost) until l2d maps the VLANs.
func TestL2dAbsentAtBoot(t *testing.T) {
	no := vlanMapTimes(runL2dVlanMap(t, "absent-nohold"))
	if v := no["OPEN 4094 Ethernet112"]; v < 200 {
		t.Errorf("the model lost the 2026-12-03 window: Vlan4094 open on the cage %.2f s", v)
	}
	out := runL2dVlanMap(t, "absent-hold")
	noOpen(t, out)
	if v, ok := vlanMapTimes(out)["MAPPED 4094"]; !ok || v < 240 || v > 241 {
		t.Errorf("Vlan4094 mapped at %v (%v), want once l2d starts at 240 s\n%s", v, ok, out)
	}
}

// Spanning tree off while the hold row is there (the dead-man,
// --teardown): l2d removes the row before it unmaps, so the VLANs go to the
// default instance and none is left held. An l2d without the release leaves
// every VLAN held with no spanning tree to place it.
func TestL2dSpanningTreeOffReleasesTheHold(t *testing.T) {
	out := runL2dVlanMap(t, "stpoff-hold")
	if strings.Contains(out, "HELD ") || strings.Contains(out, "HOLDROW") {
		t.Errorf("VLANs left held with spanning tree off:\n%s", out)
	}
}
