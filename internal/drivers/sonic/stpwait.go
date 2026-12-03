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
