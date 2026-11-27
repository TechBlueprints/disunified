package aristaeos

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A breakout cable's byte 113 (layout.go farEndSpeed,
// docs/drivers/breakout.md 16.18). far-end-20261125/ is `show interfaces
// transceiver eeprom` of the 7160 on 2026-11-25, reduced to the
// compliance and far-end fields as the earlier captures are: cage 49 a
// CWDM4 and cage 53 a CA-25G-L DAC, both "Num ends" 0 (unspecified), cage
// 50 the CA-25G-S breakout DAC, 4 ends of 1 channel.

func farEndEEPROM(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "fixtures", "arista-eos-4.26.14M", "far-end-20261125", "show-interfaces-transceiver-eeprom.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFarEndFromEOS(t *testing.T) {
	var e showTransceiverEEPROM
	if err := json.Unmarshal(farEndEEPROM(t), &e); err != nil {
		t.Fatal(err)
	}
	codes := eepromCodes(e)
	for slot, want := range map[int][2]int{49: {0, 0}, 50: {4, 1}, 53: {0, 0}} {
		if c := codes[slot]; !c.ok || c.farEnds != want[0] || c.farChannels != want[1] {
			t.Errorf("cage %d: %+v, want far ends %v", slot, c, want)
		}
	}
}

// The joined state of 2026-11-17 (module-layout-20261117/joined, cage 50
// whole at 100G) with the far-end read of the same cable, still in cage 50
// on 2026-11-25: the cage is split as a breakout cable, by byte 113 (the
// note says so; its CA-25G-S code would split it too). The whole cages
// whose modules leave byte 113 unspecified (49, 53) are not touched.
func TestBreakoutCableByFarEnd(t *testing.T) {
	dir := t.TempDir()
	src := layoutDir("joined")
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if e.Name() == "show-interfaces-transceiver-eeprom.json" {
			b = farEndEEPROM(t)
		}
		if err := os.WriteFile(filepath.Join(dir, e.Name()), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	ft := NewFixtureTransport(dir)
	c := NewCollector(ft)
	var buf bytes.Buffer
	c.Log = log.New(&buf, "", 0)
	snap, err := c.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ds := auto(snap.Ports)
	if got := c.PlanLayout(ds); !slices.Equal(got, []int{50}) {
		t.Errorf("PlanLayout = %v, want [50]", got)
	}
	if got := c.PlanPorts(ds); slices.Contains(got, 50) {
		t.Errorf("the controller-only plan has the split: %v", got)
	}
	if _, err := c.ApplyPorts(context.Background(), ds); err != nil {
		t.Fatal(err)
	}
	if got := speedLines(ft); !slices.Equal(got, []string{"Ethernet50/1: speed forced 25gfull"}) {
		t.Errorf("speed lines %q", got)
	}
	if !strings.Contains(buf.String(), "is a breakout cable with 4 far ends (SFF-8636 byte 113): split") {
		t.Errorf("not split by the far-end code: %s", buf.String())
	}
}
