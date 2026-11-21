package sonic

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"
)

// Port counters syncd never polls (docs/drivers/sonic.md §11.41). When
// orchagent starts, it hands syncd every port's PORT_STAT_COUNTER entry in
// one batch. syncd takes the supported counters from the batch's first
// port: the DX010's SAI answers no stats capability query, so syncd probes
// that one port counter by counter. It then reads each port once with that
// whole set, since the SAI has no bulk stats either. A port that lacks one
// of those counters fails the read and is never polled. A split cage's
// 25G lanes lack SAI_PORT_STAT_IF_IN_FEC_SYMBOL_ERRORS, which a 100G port
// has, so a cage that is split when swss starts has no port counters until
// the next swss restart that finds it whole. COUNTERS_DB keeps only the two
// buffer drop counters of another group, and the lane switch reports
// nothing. A port added later (a split at runtime) is probed on its own
// and is polled.
//
// The image kit's sonic-sairedis 0001 fixes it in syncd. Until a switch
// runs an image with it, and as a no-op after, the driver re-sends such a
// port's own FLEX_COUNTER_TABLE entry to syncd through FLEX_COUNTER_DB's
// consumer queue. syncd still reads that queue beside the ASIC channel,
// and takes the entry as a port of its own (addObject), probed alone. It
// does so only for a port seen without statistics in two collects at
// least counterRepairAfter apart, while other ports have them (so polling
// is on), and then not again for counterRepairEvery.

// counterRepairCommand runs counterRepairScript; its argument names it in
// the process list and the journal.
const counterRepairCommand = "sudo python3 - disunified-counters"

// counterProbe is a statistic every polled port has (COUNTERS_DB).
const counterProbe = "SAI_PORT_STAT_IF_IN_OCTETS"

var (
	// counterRepairAfter is how long a port must go without statistics
	// before the driver acts: a port syncd polls has them within its
	// group's poll interval (1 s on the DX010).
	counterRepairAfter = 5 * time.Second
	// counterRepairEvery spaces the re-sends of one port, for a port syncd
	// cannot read at all.
	counterRepairEvery = 30 * time.Minute
)

func counterRepairScript(oids []string) string {
	b, _ := json.Marshal(oids)
	return `import swsscommon.swsscommon as sw
OIDS = ` + string(b) + `
db = sw.DBConnector("FLEX_COUNTER_DB", 0, True)
ok, fv = sw.Table(db, "FLEX_COUNTER_GROUP_TABLE").get("PORT_STAT_COUNTER")
if not ok or dict(fv).get("FLEX_COUNTER_STATUS") != "enable":
    print("skip all: port counter polling is not enabled")
    raise SystemExit(0)
t = sw.Table(db, "FLEX_COUNTER_TABLE")
p = sw.ProducerTable(db, "FLEX_COUNTER_TABLE")
for oid in OIDS:
    key = "PORT_STAT_COUNTER:" + oid
    ok, fv = t.get(key)
    ids = dict(fv).get("PORT_COUNTER_ID_LIST", "") if ok else ""
    if not ids:
        print("skip", oid, "no flex counter entry")
        continue
    p.set(key, sw.FieldValuePairs([("PORT_COUNTER_ID_LIST", ids)]))
    print("resent", oid)
`
}

// unpolledPorts maps the oid of each Ethernet port in CONFIG_DB that has
// no statistics in COUNTERS_DB to its name, when at least one other port
// has them; nil when none has (polling off, or not started yet).
func unpolledPorts(db map[string]table) map[string]string {
	cfg := db["cfg_port"].byName("|")
	counters := db["counters"].byName(":")
	out := map[string]string{}
	polled := false
	for name, oid := range db["counters_map"].first() {
		if _, ok := cfg[name]; !ok || !strings.HasPrefix(name, "Ethernet") {
			continue
		}
		if _, ok := counters[oid][counterProbe]; ok {
			polled = true
			continue
		}
		out[oid] = name
	}
	if !polled {
		return nil
	}
	return out
}

// counterRepairState is what the driver keeps between collects.
type counterRepairState struct {
	since map[string]time.Time // oid -> the first collect it was seen unpolled in this episode
	next  map[string]time.Time // oid -> the earliest next re-send
}

// repairCounters re-sends the entries of the ports unpolled long enough.
// It runs at the end of a collect, under the apply lock; a failure is
// logged and leaves the snapshot alone.
func (c *Collector) repairCounters(ctx context.Context, unpolled map[string]string, now time.Time) {
	c.mu.Lock()
	st := &c.ctrRepair
	if st.since == nil {
		st.since, st.next = map[string]time.Time{}, map[string]time.Time{}
	}
	for oid := range st.since {
		if _, ok := unpolled[oid]; !ok {
			delete(st.since, oid) // polled again, or gone
		}
	}
	var due []string
	for oid := range unpolled {
		first, seen := st.since[oid]
		if !seen {
			st.since[oid] = now
			continue
		}
		if now.Sub(first) < counterRepairAfter || now.Before(st.next[oid]) {
			continue
		}
		due = append(due, oid)
		st.next[oid] = now.Add(counterRepairEvery)
	}
	c.mu.Unlock()
	if len(due) == 0 {
		return
	}
	sort.Slice(due, func(i, j int) bool { return portLess(unpolled[due[i]], unpolled[due[j]]) })
	names := make([]string, len(due))
	for i, oid := range due {
		names[i] = unpolled[oid]
	}
	out, err := c.run(ctx, counterRepairCommand, counterRepairScript(due))
	if err != nil {
		c.Log.Printf("sonic %s: no port counters for %s; re-sending their flex counter entries to syncd failed: %v (docs/drivers/sonic.md §11.41)",
			c.hostName(), strings.Join(names, ", "), err)
		return
	}
	c.Log.Printf("sonic %s: no port counters for %s; flex counter entries re-sent to syncd (docs/drivers/sonic.md §11.41): %s",
		c.hostName(), strings.Join(names, ", "), strings.Join(strings.Fields(strings.ReplaceAll(out, "\n", "; ")), " "))
}

// portLess orders Ethernet names by their number.
func portLess(a, b string) bool {
	na, nb := atoi(strings.TrimPrefix(a, "Ethernet")), atoi(strings.TrimPrefix(b, "Ethernet"))
	if na != nb {
		return na < nb
	}
	return a < b
}
