package sonic

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/TechBlueprints/disunified/internal/sshrun"
)

// A VLAN that orchagent makes sits in the switch's default STP instance,
// which forwards on every port, until disunified-l2d has given the VLAN's
// own instance every bridge port's state and moved the VLAN into it
// (docs/drivers/sonic.md §11.44). A member added before that forwards in
// the chip whatever mstpd holds -- a blocking port included -- so the port
// batch adds no member to such a VLAN until the chip holds it in its own
// instance: the batch's first lines ask l2d to look now (l2dNudge) and wait
// for it (stpMapWait), and the batch stops there if l2d has not mapped it.

// joined records VLANs the plan adds a member to.
func (pl *plan) joined(ids ...int) {
	if pl.joins == nil {
		pl.joins = map[int]bool{}
	}
	for _, id := range ids {
		pl.joins[id] = true
	}
}

// stpWaits are the VLANs the batch must wait for: joined by the plan, not
// in an instance of their own as last read (a VLAN made since never is),
// where disunified-l2d runs spanning tree (its installed config says so).
// Ascending; none where the image's own STP daemon runs or STP is off.
func (pl *plan) stpWaits() []int {
	st := pl.sim
	if len(pl.joins) == 0 || st.stpFeature || st.l2.Conf == nil || !st.l2.Conf.STP.Enabled {
		return nil
	}
	var out []int
	for id := range pl.joins {
		if !st.stpOwn[id] {
			out = append(out, id)
		}
	}
	sort.Ints(out)
	return out
}

// l2dNudge makes disunified-l2d run a pass now (its SIGHUP reload) rather
// than at its next 2 s one; it maps a VLAN it finds unmapped in that pass.
// Not fatal: an l2d that is not running fails the wait instead.
const l2dNudge = "sudo systemctl reload disunified-l2d >/dev/null 2>&1 || true"

// stpMapWaitLimit bounds stpMapWait: l2d maps a VLAN within one pass (2 s,
// or at once on the nudge) of orchagent making it, and waits at most
// mapWait for the instance's states to reach the chip.
const stpMapWaitLimit = 20

// stpMapWaitScript waits until the chip holds each VLAN of sys.argv[2:] in
// an STP instance of its own -- ASIC_DB's SAI_VLAN_ATTR_STP_INSTANCE set and
// not one of the objects the SAI made at start (COLDVIDS, the default
// instance among them) nor the holding instance an image with sonic-swss
// 0006 publishes (STATE_DB STP_TABLE|GLOBAL hold_instance, §11.45; a held
// VLAN forwards nothing, but it is not mapped either) -- or l2d's spanning
// tree is off (STATE_DB
// DUI_STP_TABLE|Bridge, l2d's own; absent where l2d never ran). Exits 1
// with the reason after sys.argv[1] seconds. Read-only; stdin is not read.
const stpMapWaitScript = `import sys, time
from swsscommon.swsscommon import SonicV2Connector
limit, vids = float(sys.argv[1]), sys.argv[2:]
db = SonicV2Connector(use_unix_socket_path=True)
db.connect(db.STATE_DB)
db.connect(db.ASIC_DB)
end = time.time() + limit
while True:
    if db.get(db.STATE_DB, "DUI_STP_TABLE|Bridge", "enabled") != "yes":
        sys.exit(0)
    cold = db.get_all(db.ASIC_DB, "COLDVIDS") or {}
    hold = db.get(db.STATE_DB, "STP_TABLE|GLOBAL", "hold_instance")
    own = set()
    for k in db.keys(db.ASIC_DB, "ASIC_STATE:SAI_OBJECT_TYPE_VLAN:*") or []:
        h = db.get_all(db.ASIC_DB, k) or {}
        inst = h.get("SAI_VLAN_ATTR_STP_INSTANCE")
        if inst and inst not in cold and inst != hold:
            own.add(h.get("SAI_VLAN_ATTR_VLAN_ID"))
    left = [v for v in vids if v not in own]
    if not left:
        sys.exit(0)
    if time.time() > end:
        print("%s not in a spanning-tree instance of its own in the chip after %d s (disunified-l2d maps a new VLAN within a pass; is it running?): no member joins it until it is, or it would forward on every port, blocking ones too (docs/drivers/sonic.md 11.44)" % (", ".join("Vlan" + v for v in left), limit))
        sys.exit(1)
    time.sleep(0.1)
`

// stpMapWait is the batch line that runs stpMapWaitScript for ids: one
// line, the script as a JSON string literal handed to exec (bridgePortWait's
// form).
func stpMapWait(ids []int) string {
	lit, _ := json.Marshal(stpMapWaitScript)
	args := make([]string, len(ids))
	for i, id := range ids {
		args[i] = strconv.Itoa(id)
	}
	return fmt.Sprintf("python3 -c %s %d %s </dev/null", sshrun.ShellQuote("exec("+string(lit)+")"), stpMapWaitLimit, strings.Join(args, " "))
}

// stpWaitVLANs are the VLANs of a stpMapWait line, nil for another.
func stpWaitVLANs(w []string) []string {
	if len(w) >= 6 && w[0] == "python3" && w[1] == "-c" && w[len(w)-1] == "</dev/null" &&
		strings.Contains(w[2], "SAI_VLAN_ATTR_STP_INSTANCE") && w[3] == strconv.Itoa(stpMapWaitLimit) {
		return w[4 : len(w)-1]
	}
	return nil
}

// stpLeave shuts the cage's interfaces that are up and waits for their
// spanning-tree state to be down and taken, ahead of a breakout, where
// disunified-l2d runs spanning tree (docs/drivers/sonic.md §11.51.3).
//
// `config interface breakout` shuts the port and deletes it a few
// milliseconds later. l2d hears the shut port's state change while it is
// still in Bridge and writes "disabled" for it; orchagent runs portsorch
// before StpOrch in each pass, so the port's last VLAN member and its bridge
// port go first, and StpOrch then makes the port a bridge port again for the
// late state (addStpPort). Nothing removes that one: orchagent keeps the
// port ("Cannot remove port as bridge port OID is present"), and the CLI
// gives up after a minute with no PORT row for the cage. A port that is down
// has nothing left to say when it leaves, so it is made so first.
//
// If the batch ends before the breakout, the port stays shut until the next
// apply, which sees it down against the push and starts it.
func (pl *plan) stpLeave(idx int, ports []string, write func(int, string, func(*swState))) {
	st := pl.sim
	if st.stpFeature || st.l2.Conf == nil || !st.l2.Conf.STP.Enabled {
		return
	}
	var up []string
	for _, p := range ports {
		if st.field(p, "admin_status") == "up" {
			up = append(up, p)
		}
	}
	if len(up) == 0 {
		return
	}
	for _, p := range up {
		lane := p
		write(idx, "config interface shutdown "+lane, func(s *swState) { s.setField(lane, "admin_status", "down") })
	}
	write(idx, stpDownWait(up), nil)
}

// stpDownWaitLimit bounds stpDownWait: l2d hears the kernel's state change
// at once and orchagent takes the write within a second.
const stpDownWaitLimit = 10

// stpDownWaitScript waits until each port of sys.argv[2:] is disabled in the
// kernel bridge (or no member of it), l2d's row for it says so in every VLAN
// CONFIG_DB has, and none of its rows is still queued for orchagent (the
// producer's _STP_PORT_STATE_TABLE key), on two reads 0.2 s apart -- or l2d's
// spanning tree is off. Exits 1 with the reason after sys.argv[1] seconds.
// Read-only; stdin is not read.
const stpDownWaitScript = `import sys, time
from swsscommon.swsscommon import SonicV2Connector
limit, ports = float(sys.argv[1]), sys.argv[2:]
db = SonicV2Connector(use_unix_socket_path=True)
db.connect(db.STATE_DB)
db.connect(db.APPL_DB)
db.connect(db.CONFIG_DB)
def busy(p):
    try:
        with open("/sys/class/net/%s/brport/state" % p) as f:
            if f.read().strip() != "0":
                return True
    except OSError:
        pass
    if db.keys(db.APPL_DB, "_STP_PORT_STATE_TABLE:%s:*" % p):
        return True
    for k in db.keys(db.APPL_DB, "STP_PORT_STATE_TABLE:%s:*" % p) or []:
        if db.get(db.APPL_DB, k, "state") != "0" and db.exists(db.CONFIG_DB, "VLAN|Vlan" + k.rsplit(":", 1)[1]):
            return True
    return False
end, quiet = time.time() + limit, 0
while True:
    if db.get(db.STATE_DB, "DUI_STP_TABLE|Bridge", "enabled") != "yes":
        sys.exit(0)
    left = [p for p in ports if busy(p)]
    quiet = 0 if left else quiet + 1
    if quiet == 2:
        sys.exit(0)
    if time.time() > end:
        print("%s: shut, but its spanning-tree state has not settled after %d s (is disunified-l2d running?); not broken out (a state that arrives as the port goes keeps orchagent from removing it, docs/drivers/sonic.md 11.51.3)" % (", ".join(left) or "the cage", limit))
        sys.exit(1)
    time.sleep(0.2)
`

// stpDownWait is the batch line that runs stpDownWaitScript for ports, in
// stpMapWait's form.
func stpDownWait(ports []string) string {
	lit, _ := json.Marshal(stpDownWaitScript)
	return fmt.Sprintf("python3 -c %s %d %s </dev/null", sshrun.ShellQuote("exec("+string(lit)+")"), stpDownWaitLimit, strings.Join(ports, " "))
}

// stpDownPorts are the ports of a stpDownWait line, nil for another.
func stpDownPorts(w []string) []string {
	if len(w) >= 6 && w[0] == "python3" && w[1] == "-c" && w[len(w)-1] == "</dev/null" &&
		strings.Contains(w[2], "_STP_PORT_STATE_TABLE:%s:*") && w[3] == strconv.Itoa(stpDownWaitLimit) {
		return w[4 : len(w)-1]
	}
	return nil
}
