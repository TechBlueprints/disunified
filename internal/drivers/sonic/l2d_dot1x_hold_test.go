package sonic

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// dot1xVLANFixture is the lab VS's MAC authentication run with
// RADIUS-assigned VLANs (docs/drivers/sonic.md §11.26.16): hostapd's
// integrated RADIUS server's answers, each with the request it answered.
const dot1xVLANFixture = "../../../docs/fixtures/sonic-vs-igmp-202511.20261101-de9675d44/dot1x-radius-vlan-20261201.txt"

// dot1xHostapdVLANFixture is the hostapd spike on the lab VS (§11.26.16):
// hostapd's station replies for a host with a RADIUS-assigned VLAN and one
// without.
const dot1xHostapdVLANFixture = "../../../docs/fixtures/sonic-vs-igmp-202511.20261101-de9675d44/dot1x-hostapd-vlan-20261201.txt"

// l2d's hold VLAN and RADIUS-assigned VLANs (§11.26.15-17) against fakes,
// with orchagent's VLAN-member rules modelled as portsorch applies them (an
// untagged member's removal resets the PVID, an emptied port loses its
// bridge port) and the captured answers: an accept naming VLAN 200 moves
// the port out of the hold VLAN through the anchor and only then writes the
// host's entry and RETURN; a second host whose accept differs is refused
// and counted; a host passing traffic the CPU never sees stays past its
// idle timeout on the port's receive counters, a silent one goes and the
// port returns to the hold VLAN; a VLAN name and a reject are refused; the
// tagged form of the attributes is read; VLAN 1 is the native stand-in; a
// restart writes nothing; an interrupted move drops its hosts and finishes
// towards the hold VLAN; a swss restart re-places what l2d vouches for; the
// teardown moves the port back; dynvlan off ignores the attributes; and
// without a hold VLAN in the config nothing moves. At no step is the port a
// member of a real VLAN no admitted host of it is placed in, nor does it
// lose its bridge port, nor does the kernel chain pass a never-admitted
// source.
func TestL2dDot1XHoldVLAN(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	out, err := exec.Command(py, "-I", filepath.Join("testdata", "l2d_dot1x_hold.py"), "l2d.py", dot1xVLANFixture, dot1xHostapdVLANFixture).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	kernelAtomic(t, string(out))
	steps := map[string][]string{}
	var order []string
	cur := ""
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if s, ok := strings.CutPrefix(line, "STEP "); ok {
			cur = s
			order = append(order, s)
			continue
		}
		steps[cur] = append(steps[cur], line)
		if strings.HasPrefix(line, "OPEN ") || strings.HasPrefix(line, "BRIDGE_PORT_REMOVED") {
			t.Errorf("%s: %s", cur, line)
		}
	}
	index := func(step, prefix string) int {
		for i, l := range steps[step] {
			if strings.HasPrefix(l, prefix) {
				return i
			}
		}
		return -1
	}
	has := func(step, line string) bool { i := index(step, line); return i >= 0 && steps[step][i] == line }
	count := func(step, prefix string) int {
		n := 0
		for _, l := range steps[step] {
			if strings.HasPrefix(l, prefix) {
				n++
			}
		}
		return n
	}
	show := func(step string) string { return strings.Join(steps[step], "\n") }
	stateOf := func(step, what string) string {
		for i := len(steps[step]) - 1; i >= 0; i-- {
			if v, ok := strings.CutPrefix(steps[step][i], "STATE "+what+" "); ok {
				return v
			}
		}
		return ""
	}
	if len(order) != 24 { // the last, "move during the gate", is TestL2dGateDot1XPlacedPort's
		t.Fatalf("steps %v", order)
	}

	if s := "start"; stateOf(s, "appl") != `["VLAN_MEMBER_TABLE:Vlan4093:Ethernet8"]` || count(s, "PST VLAN_MEMBER_TABLE") != 0 {
		t.Errorf("start: the port stays in the hold VLAN, nothing moved:\n%s", show(s))
	}

	a := "accept vlan 200"
	anchor := index(a, "PST VLAN_MEMBER_TABLE Vlan4092:Ethernet8 tagging_mode=tagged")
	out200 := index(a, "PSTDEL VLAN_MEMBER_TABLE Vlan4093:Ethernet8")
	in200 := index(a, "PST VLAN_MEMBER_TABLE Vlan200:Ethernet8 tagging_mode=untagged")
	anchorOut := index(a, "PSTDEL VLAN_MEMBER_TABLE Vlan4092:Ethernet8")
	fdb := index(a, "PST FDB_TABLE Vlan200:02:00:00:00:0a:01 port=Ethernet8 type=static")
	ret := index(a, "EB -A DUI_DOT1X -i Ethernet8 -s 02:00:00:00:0a:01 -j RETURN")
	if anchor < 0 || !(anchor < out200 && out200 < in200 && in200 < anchorOut && anchorOut < fdb && anchorOut < ret) ||
		!has(a, "ASIC Ethernet8 pvid=200 members=200u bp=1") || stateOf(a, "kernel") != "[[200, false]]" ||
		!strings.Contains(stateOf(a, "chain"), `"-s", "02:00:00:00:0a:01", "-j", "RETURN"`) ||
		!strings.Contains(stateOf(a, "row"), `"vlan": "200", "vlans": "200u"`) ||
		stateOf(a, "cfg") != `["VLAN_MEMBER|Vlan4093|Ethernet8"]` {
		t.Errorf("%s: anchor in, hold out, 200 in, anchor out, then the entry and the RETURN; CONFIG_DB untouched:\n%s", a, show(a))
	}

	d := "a second host whose accept differs"
	if !strings.Contains(show(d), "refused on Ethernet8: its accept places it in the port's own VLANs, and the port's hosts are in VLAN 200") ||
		!strings.Contains(stateOf(d, "row"), `"failures": "1", "last_failed_mac": "02:00:00:00:0a:02"`) || count(d, "PST ") != 0 {
		t.Errorf("%s: refused and counted, nothing written:\n%s", d, show(d))
	}

	if s := "idle, passing traffic"; !strings.Contains(stateOf(s, "row"), `"authorized": "02:00:00:00:0a:01"`) || strings.Contains(show(s), "no longer authorised") {
		t.Errorf("%s: a host passing traffic the CPU never sees stayed past its timeout (11.26.16):\n%s", s, show(s))
	}
	if s := "idle, silent"; !strings.Contains(show(s), "no longer authorised on Ethernet8 (idle for 40s)") ||
		stateOf(s, "appl") != `["VLAN_MEMBER_TABLE:Vlan4093:Ethernet8"]` || stateOf(s, "fdb") != "[]" ||
		index(s, "PSTDEL FDB_TABLE") > index(s, "PST VLAN_MEMBER_TABLE Vlan4093") {
		t.Errorf("%s: the silent host goes, its entry first, the port back in the hold VLAN:\n%s", s, show(s))
	}
	if s := "accept naming a name"; !strings.Contains(show(s), "refused on Ethernet8: its accept's VLAN attributes are not a VLAN id") || count(s, "PST VLAN_MEMBER_TABLE") != 0 {
		t.Errorf("%s:\n%s", s, show(s))
	}
	if s := "accept vlan 200, tag 1"; !has(s, "ASIC Ethernet8 pvid=200 members=200u bp=1") || stateOf(s, "fdb") != `["FDB_TABLE:Vlan200:02:00:00:00:0a:04"]` {
		t.Errorf("%s: the tagged form of the attributes:\n%s", s, show(s))
	}
	// (A new l2d writes its chain once, the same rules in one transaction,
	// as it does without the hold VLAN.)
	if s := "restart"; count(s, "PST") != 0 || count(s, "KERNEL") != 0 || !strings.Contains(stateOf(s, "chain"), `"-s", "02:00:00:00:0a:04", "-j", "RETURN"`) ||
		!strings.Contains(show(s), "kept over a restart (VLAN 200)") {
		t.Errorf("%s: a restart writes nothing to APPL_DB or the kernel and keeps the host in its VLAN:\n%s", s, show(s))
	}
	i := "interrupted move"
	if drop, back := index(i, "PSTDEL FDB_TABLE Vlan200:02:00:00:00:0a:04"), index(i, "PST VLAN_MEMBER_TABLE Vlan4093:Ethernet8 tagging_mode=untagged"); drop < 0 || back < drop ||
		stateOf(i, "appl") != `["VLAN_MEMBER_TABLE:Vlan4093:Ethernet8"]` || strings.Contains(stateOf(i, "chain"), "RETURN") ||
		strings.Contains(show(i), "Vlan4092:02:") {
		t.Errorf("%s: its host dropped first, the move finished to the hold VLAN:\n%s", i, show(i))
	}
	if s := "reject"; !strings.Contains(show(s), "refused by its MAC address") || count(s, "PST VLAN_MEMBER_TABLE") != 0 {
		t.Errorf("%s:\n%s", s, show(s))
	}
	if s := "accept vlan 1"; !has(s, "ASIC Ethernet8 pvid=4094 members=4094u bp=1") || !strings.Contains(show(s), "(VLAN 1 (Vlan4094))") {
		t.Errorf("%s: VLAN 1 is the native stand-in:\n%s", s, show(s))
	}
	if s := "swss restart"; stateOf(s, "appl") != `["VLAN_MEMBER_TABLE:Vlan4094:Ethernet8"]` || stateOf(s, "fdb") != `["FDB_TABLE:Vlan4094:02:00:00:00:0a:06"]` {
		t.Errorf("%s: the MAC-authenticated host placed again, its entry written again:\n%s", s, show(s))
	}
	if s := "teardown"; stateOf(s, "appl") != `["VLAN_MEMBER_TABLE:Vlan4093:Ethernet8"]` || stateOf(s, "kernel") != "[[4093, false]]" ||
		stateOf(s, "row") != "{}" || index(s, "DEL DUI_DOT1X_TABLE|Ethernet8") < index(s, "PST VLAN_MEMBER_TABLE Vlan4093:Ethernet8") {
		t.Errorf("%s: the port back in its CONFIG_DB VLAN, then its row gone with its count (§11.26.17):\n%s", s, show(s))
	}
	if s := "teardown, a fresh process"; stateOf(s, "learn") != `"drop"` || stateOf(s, "rows") != "[]" ||
		index(s, "DEL DUI_DOT1X_TABLE|Ethernet8") < index(s, "PST PORT_TABLE Ethernet8 learn_mode=drop") {
		t.Errorf("%s: an earlier l2d's cpu_trap back to CONFIG_DB's drop before the chain goes, the row read first and removed last:\n%s", s, show(s))
	}
	if s := "dynvlan off"; !has(s, "ASIC Ethernet8 pvid=4094 members=4094u bp=1") || !strings.Contains(show(s), "(the port's own VLANs)") {
		t.Errorf("%s: an accept's VLAN is ignored, the port's own VLANs:\n%s", s, show(s))
	}
	// Credentials (auto): hostapd's vlan_id places the host; the port opens
	// to every host only once it is in that VLAN; a logoff closes it and
	// takes it back to the hold VLAN; no vlan_id is the port's own VLANs; a
	// hostapd that cannot read a VLAN gets no dynamic_vlan, and its hosts
	// are refused and deauthenticated while the profile assigns VLANs.
	if s := "credentials conf"; !strings.Contains(stateOf(s, "hostapd conf"), `"dynamic_vlan=1"`) || !strings.Contains(stateOf(s, "hostapd conf"), `Ethernet8.vlans"`) ||
		stateOf(s, "vlan file") != `[[1, "Vlan4094"], [200, "Vlan200"]]` {
		t.Errorf("%s: hostapd's VLAN settings:\n%s", s, show(s))
	}
	c := "credentials vlan 200"
	if m, l := index(c, "PSTDEL VLAN_MEMBER_TABLE Vlan4092:Ethernet8"), index(c, "PST PORT_TABLE Ethernet8 learn_mode=hardware"); m < 0 || l < m ||
		!has(c, "ASIC Ethernet8 pvid=200 members=200u bp=1") || stateOf(c, "learn") != `"hardware"` ||
		!strings.Contains(stateOf(c, "row"), `"vlan": "200"`) || !strings.Contains(stateOf(c, "ctrl"), `"STA 02:00:00:00:0b:10"`) {
		t.Errorf("%s: placed by vlan_id, opened only after the move:\n%s", c, show(c))
	}
	if s := "credentials logoff"; stateOf(s, "appl") != `["VLAN_MEMBER_TABLE:Vlan4093:Ethernet8"]` || stateOf(s, "learn") != `"drop"` {
		t.Errorf("%s: closed and back in the hold VLAN:\n%s", s, show(s))
	}
	if s := "credentials no vlan"; !has(s, "ASIC Ethernet8 pvid=4094 members=4094u bp=1") || !strings.Contains(stateOf(s, "row"), `"vlan": "0"`) {
		t.Errorf("%s: no vlan_id, the port's own VLANs:\n%s", s, show(s))
	}
	if s := "credentials, no answer about the vlan"; strings.Count(show(s), `"DEAUTHENTICATE 02:00:00:00:0b:10"`) != 2 ||
		count(s, "PST VLAN_MEMBER_TABLE") != 0 || stateOf(s, "fdb") != "[]" {
		t.Errorf("%s: refused and deauthenticated:\n%s", s, show(s))
	}
	if s := "credentials, hostapd without vlan parsing"; !strings.Contains(show(s), "cannot read a RADIUS-assigned VLAN") ||
		!strings.Contains(stateOf(s, "ctrl"), `"DEAUTHENTICATE 02:00:00:00:0b:10"`) || count(s, "PST VLAN_MEMBER_TABLE") != 0 ||
		stateOf(s, "hostapd conf") != "[]" {
		t.Errorf("%s: refused and deauthenticated, no dynamic_vlan for it:\n%s", s, show(s))
	}
	// A host swapped on a port whose link stays up (the dock): A admitted to
	// VLAN 200 and then gone, B (no VLAN) sending, refused while A holds the
	// port, its frames in the port's receive counters. B's frames must not
	// keep A admitted: A goes at the idle timeout (40 s), the port returns
	// to the hold VLAN, and B is admitted at its first request after its
	// quiet period, with one failure counted.
	w := "swap"
	revoked, admittedB := index(w, "LOG 802.1X: 02:00:00:00:0a:01 no longer authorised on Ethernet8 (idle for 40s)"),
		index(w, "LOG 802.1X: 02:00:00:00:0a:02 authorised on Ethernet8 by its MAC address (the port's own VLANs)")
	if revoked < 0 || admittedB < revoked || !has(w, `STATE at [40, "02:00:00:00:0a:01", "1"]`) ||
		!has(w, `STATE at [50, "", "1"]`) || !has(w, `STATE at [70, "02:00:00:00:0a:02", "1"]`) ||
		!has(w, `STATE at [100, "02:00:00:00:0a:02", "1"]`) || stateOf(w, "appl") != `["VLAN_MEMBER_TABLE:Vlan4094:Ethernet8"]` {
		t.Errorf("%s: the absent host freed the port at its timeout, the other admitted after:\n%s", w, show(w))
	}
	if s := "no hold vlan"; count(s, "PST VLAN_MEMBER_TABLE") != 0 || count(s, "KERNEL") != 0 ||
		!has(s, "PST FDB_TABLE Vlan4094:02:00:00:00:0a:01 port=Ethernet8 type=static") || strings.Contains(stateOf(s, "row"), `"vlan"`) {
		t.Errorf("%s: without a hold VLAN, the build before 2026-12-01:\n%s", s, show(s))
	}
}

// The release gate and the settle guard (§11.46) hold a port to what
// orchagent was asked for it. An 802.1X port l2d has placed in its host's
// VLAN is, in CONFIG_DB, still a member of the hold VLAN alone; held to
// CONFIG_DB it would never read complete (the gate would wait GATE_MAX with
// every port blocking, the guard would hold the port for good). The run
// above's chip check: complete in the hold VLAN, "under way" while the move
// runs (CONFIG_DB alone would call it complete), complete once placed (CONFIG_DB
// alone: the hold VLAN's member missing, the mutation), complete back in the
// hold VLAN.
func TestL2dGateDot1XPlacedPort(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	out, err := exec.Command(py, "-I", filepath.Join("testdata", "l2d_dot1x_hold.py"), "l2d.py", dot1xVLANFixture, dot1xHostapdVLANFixture).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, want := range []string{
		"CHIP held l2d=complete cfg=complete",
		"CHIP moving l2d=an 802.1X VLAN move under way cfg=complete",
		"CHIP placed l2d=complete cfg=VLAN members 4093 missing",
		"CHIP back l2d=complete cfg=complete",
		// a move's first step waits for its VLANs' mapping during the gate too
		"STATE gate move [0, false]",
		"STATE gate move mapped [1, true]",
	} {
		if !strings.Contains(string(out), want+"\n") {
			t.Errorf("no %q in the chip checks:\n%s", want, grepLines(string(out), "CHIP "))
		}
	}
}

func grepLines(out, prefix string) string {
	var b strings.Builder
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			b.WriteString(l + "\n")
		}
	}
	return b.String()
}
