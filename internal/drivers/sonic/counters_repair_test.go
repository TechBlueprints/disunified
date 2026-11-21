package sonic

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Port counters syncd never polls (docs/drivers/sonic.md §11.41), against
// the DX010 of 2026-11-21: cage 3 split 4x25G since before the last swss
// restart, so syncd's start-up batch left its lanes unpolled.
// collect-lane-counters.txt was taken after Ethernet8's entry had been
// re-sent by hand: Ethernet8 has 67 statistics, Ethernet9-11 only the two
// buffer drop counters of another group, every whole port 68.
const fixtureLaneCounters = "../../../docs/fixtures/sonic-igmp-202511.20261116-6c8eb1cf7/collect-lane-counters.txt"

func TestUnpolledPortsOfTheCapture(t *testing.T) {
	fr, err := NewFixtureRunner(fixtureLaneCounters)
	if err != nil {
		t.Fatal(err)
	}
	db := map[string]table{}
	for _, s := range []string{"cfg_port", "counters_map", "counters"} {
		if db[s], err = parseTable(s, sections(fr.Fixture)[s]); err != nil {
			t.Fatal(err)
		}
	}
	want := map[string]string{
		"oid:0x10000000005cf": "Ethernet9",
		"oid:0x10000000005d0": "Ethernet10",
		"oid:0x10000000005d1": "Ethernet11",
	}
	if got := unpolledPorts(db); !reflect.DeepEqual(got, want) {
		t.Errorf("unpolled %v, want %v", got, want)
	}
	// With no port polled at all (counter polling off), nothing is.
	db["counters"] = table{}
	if got := unpolledPorts(db); got != nil {
		t.Errorf("with no port polled: %v", got)
	}
}

func TestUnpolledLanesAreResentToSyncd(t *testing.T) {
	ctx := context.Background()
	defer func(a, e time.Duration) { counterRepairAfter, counterRepairEvery = a, e }(counterRepairAfter, counterRepairEvery)
	counterRepairAfter = 0

	r := rig20261106(t, fixtureLaneCounters)
	// What a re-sent lane then has: Ethernet8's hash, captured after its
	// re-send.
	r.fr.CountersAfterResend = r.fr.table("counters")["COUNTERS:oid:0x10000000005ce"]
	if len(r.fr.CountersAfterResend) != 67 {
		t.Fatalf("Ethernet8 has %d statistics in the capture, want 67", len(r.fr.CountersAfterResend))
	}
	fec := func() []bool {
		v, err := r.c.Lanes(3)
		if err != nil {
			t.Fatal(err)
		}
		var out []bool
		for _, l := range v.Lanes {
			out = append(out, l.Health.HasFECCounters)
		}
		return out
	}
	// Start's collect saw them first: nothing is sent yet.
	if len(r.fr.CounterResends) != 0 {
		t.Fatalf("re-sent at start: %v", r.fr.CounterResends)
	}
	if got := fec(); !reflect.DeepEqual(got, []bool{true, false, false, false}) {
		t.Fatalf("lanes with FEC counters before: %v", got)
	}

	// The next collect sends the three, in port order, in one call.
	if _, err := r.c.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{"oid:0x10000000005cf", "oid:0x10000000005d0", "oid:0x10000000005d1"}}
	if !reflect.DeepEqual(r.fr.CounterResends, want) {
		t.Fatalf("re-sent %v, want %v", r.fr.CounterResends, want)
	}
	if !strings.Contains(r.log.String(), "no port counters for Ethernet9, Ethernet10, Ethernet11; flex counter entries re-sent to syncd") {
		t.Errorf("log: %s", r.log.String())
	}

	// Polled since: the lanes report their counters and nothing more is sent.
	for i := 0; i < 2; i++ {
		if _, err := r.c.Collect(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := fec(); !reflect.DeepEqual(got, []bool{true, true, true, true}) {
		t.Errorf("lanes with FEC counters after: %v", got)
	}
	if len(r.fr.CounterResends) != 1 {
		t.Errorf("re-sent again: %v", r.fr.CounterResends)
	}
	for _, c := range r.fr.Commands {
		if c != counterRepairCommand {
			t.Errorf("another write: %q", c)
		}
	}
}

// A port the re-send does not help is sent again only after
// counterRepairEvery, and a port that is only briefly unpolled (a split at
// runtime, polled within a second) is never sent.
func TestCounterResendIsSpaced(t *testing.T) {
	ctx := context.Background()
	defer func(a, e time.Duration) { counterRepairAfter, counterRepairEvery = a, e }(counterRepairAfter, counterRepairEvery)

	counterRepairAfter = time.Hour
	r := rig20261106(t, fixtureLaneCounters)
	for i := 0; i < 3; i++ {
		if _, err := r.c.Collect(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.fr.CounterResends) != 0 {
		t.Fatalf("re-sent before counterRepairAfter: %v", r.fr.CounterResends)
	}

	counterRepairAfter, counterRepairEvery = 0, time.Hour
	r = rig20261106(t, fixtureLaneCounters) // CountersAfterResend unset: syncd still polls nothing
	for i := 0; i < 4; i++ {
		if _, err := r.c.Collect(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.fr.CounterResends) != 1 {
		t.Fatalf("%d re-sends within counterRepairEvery, want 1", len(r.fr.CounterResends))
	}
	// An hour on.
	r.c.mu.Lock()
	for oid := range r.c.ctrRepair.next {
		r.c.ctrRepair.next[oid] = time.Now().Add(-time.Second)
	}
	r.c.mu.Unlock()
	if _, err := r.c.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if len(r.fr.CounterResends) != 2 {
		t.Errorf("%d re-sends once counterRepairEvery passed, want 2", len(r.fr.CounterResends))
	}
}
