package sonic

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// The DX010's keyspace events of STATE_DB ASIC_TEMPERATURE_INFO, 95 s on
// 2026-11-27 with the poller on (10 s): three HSETs per poll within 11 ms,
// and the key's fields 0.3 s after each burst.
const asicTempEvents = "../../../docs/fixtures/sonic-igmp-202511.20261116-6c8eb1cf7/asic-temp-events-20261127.ndjson"

func runAsicTemp(t *testing.T, scenario string) []string {
	t.Helper()
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not found")
	}
	out, err := exec.Command(py, "-I", filepath.Join("testdata", "asic_temp.py"), "asic-temp.py", asicTempEvents, scenario, t.TempDir()).CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	return strings.Split(strings.TrimSpace(string(out)), "\n")
}

// capturedReadings is the highest monitor field of each poll in the capture,
// in whole degrees: what each write must hold.
func capturedReadings(t *testing.T) []int {
	t.Helper()
	f, err := os.Open(asicTempEvents)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []int
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var row struct {
			Fields map[string]string `json:"fields"`
		}
		if err := json.Unmarshal(sc.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		if row.Fields == nil {
			continue
		}
		best := 0
		for k, v := range row.Fields {
			if n, _ := strconv.Atoi(v); (k == "maximum_temperature" || strings.HasPrefix(k, "temperature_")) && n > best {
				best = n
			}
		}
		out = append(out, best)
	}
	return out
}

// The helper writes one file per poll, after the burst settles: the poll's
// time, then the highest monitor in millidegrees. A poll whose fields are
// orchagent's zeros, one with a field that is not a number, and a deleted
// key each remove the file at once (fancontrol: full speed), and the next
// good poll writes it again; each change is logged once. A minute without
// an event subscribes afresh and leaves the file to age out.
func TestAsicTempHelper(t *testing.T) {
	want := capturedReadings(t)
	if len(want) != 10 {
		t.Fatalf("the capture has %d polls", len(want))
	}
	for name, c := range map[string]struct {
		removedAt int // the poll whose write is a removal, -1 none; for del, the removal follows that poll
		extra     bool
	}{"replay": {-1, false}, "zeros": {2, false}, "garbage": {4, false}, "del": {5, true}} {
		lines := runAsicTemp(t, name)
		var writes []string
		removes, subs, quiet := 0, 0, 0
		for _, l := range lines {
			switch {
			case strings.HasPrefix(l, "WRITE "):
				writes = append(writes, l)
			case strings.HasPrefix(l, "REMOVE "):
				removes++
				writes = append(writes, l)
			case strings.HasPrefix(l, "SUBSCRIBE "):
				subs++
				if l != "SUBSCRIBE __keyspace@6__:ASIC_TEMPERATURE_INFO" {
					t.Errorf("%s: %s", name, l)
				}
			case strings.Contains(l, "no poll of ASIC_TEMPERATURE_INFO for 60 s; subscribing again"):
				quiet++
			}
		}
		n := 10
		if c.extra {
			n = 11
		}
		if len(writes) != n || subs != 2 || quiet != 1 || lines[len(lines)-1] != "END file" {
			t.Fatalf("%s: %d writes, %d subscriptions, %d quiet notes:\n%s", name, len(writes), subs, quiet, strings.Join(lines, "\n"))
		}
		if (c.removedAt >= 0) != (removes == 1) || removes > 1 {
			t.Errorf("%s: %d removals", name, removes)
		}
		poll := 0
		for i, w := range writes {
			f := strings.Fields(w)
			if f[0] == "REMOVE" {
				if c.extra {
					continue // the del's own event, after poll removedAt
				}
				if poll != c.removedAt {
					t.Errorf("%s: removal at poll %d, want %d", name, poll, c.removedAt)
				}
				poll++
				continue
			}
			parts := strings.Split(f[2], "|")
			at, _ := strconv.ParseFloat(f[1], 64)
			if len(parts) != 3 || parts[2] != "" || parts[0] != strconv.Itoa(int(at)) || parts[1] != strconv.Itoa(want[poll]*1000) {
				t.Errorf("%s: write %d is %q, want %d|%d|", name, i, f[2], int(at), want[poll]*1000)
			}
			poll++
		}
		logs := strings.Join(lines, "\n")
		if c.removedAt >= 0 && (strings.Count(logs, "LOG no reading in ASIC_TEMPERATURE_INFO") != 1 || strings.Count(logs, "LOG 86 C from ASIC_TEMPERATURE_INFO") != 2) {
			t.Errorf("%s: logs:\n%s", name, logs)
		}
	}
}
