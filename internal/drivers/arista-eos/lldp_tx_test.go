package aristaeos

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The running config with `no lldp transmit` on the empty test cage's
// lane 1, captured 2026-11-28 (lldp-transmit-20261128/, with `show lldp`
// listing that lane txEnabled false and the others true).
func TestLLDPTxOffFromCapture(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "fixtures", "arista-eos-4.26.14M", "lldp-transmit-20261128", "show-running-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rc showRunningConfig
	if err := json.Unmarshal(b, &rc); err != nil {
		t.Fatal(err)
	}
	if got := lldpTxOffFrom(rc); !reflect.DeepEqual(got, map[string]bool{"Ethernet50/1": true}) {
		t.Errorf("lldpTxOffFrom = %v, want Ethernet50/1 only", got)
	}
}

func lldpLines(batch []string) []string {
	var out []string
	for i, c := range batch {
		if c == lldpTxOffLine || c == lldpTxOnLine {
			out = append(out, batch[i-1]+" | "+c)
		}
	}
	return out
}

// An owned cage's lanes stop transmitting LLDP; detached, they transmit
// again; neither is a controller change for the first-push hold.
func TestOwnedLanesSendNoLLDP(t *testing.T) {
	c, ft, _ := splitCollector(t, "split-cage54", false)
	snap, err := c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ds := desiredFrom(snap.Ports)
	apply := func() []string {
		t.Helper()
		n := len(ft.Configured)
		if _, err := c.ApplyPorts(context.Background(), ds); err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, b := range ft.Configured[n:] {
			lines = append(lines, lldpLines(b)...)
		}
		return lines
	}
	settle := func(name string) {
		t.Helper()
		if _, err := c.Collect(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := apply(); len(got) != 0 {
			t.Errorf("%s: the next apply wrote %q", name, got)
		}
	}
	if got := apply(); len(got) != 0 {
		t.Fatalf("no lane switch: wrote %q (the capture transmits everywhere)", got)
	}

	if err := c.AttachLaneSwitch(54, devicemodel.Attachment{MAC: childMAC, Name: "lane-switch"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	if planned := c.PlanPorts(ds); len(planned) != 0 {
		t.Errorf("attached: PlanPorts %v, want none", planned)
	}
	want := []string{
		"interface Ethernet54/1 | no lldp transmit", "interface Ethernet54/2 | no lldp transmit",
		"interface Ethernet54/3 | no lldp transmit", "interface Ethernet54/4 | no lldp transmit",
	}
	if got := apply(); !reflect.DeepEqual(got, want) {
		t.Errorf("attached:\n got %q\nwant %q", got, want)
	}
	settle("attached")

	c.DetachLaneSwitch(54)
	if _, err := c.Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	for i := range want {
		want[i] = strings.Replace(want[i], "no lldp transmit", "lldp transmit", 1)
	}
	if got := apply(); !reflect.DeepEqual(got, want) {
		t.Errorf("detached:\n got %q\nwant %q", got, want)
	}
	settle("detached")
	for _, u := range ft.Unmodelled {
		if strings.Contains(u, "lldp") {
			t.Errorf("unmodelled: %s", u)
		}
	}
}
