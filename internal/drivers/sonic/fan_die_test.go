package sonic

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// fixtureFanDie is the DX010 on 2026-11-27 at 10:09 MST, read with the
// collector of that day: the five-sensor Quiet table at Clint's 20 % floor
// (PWM 51) in all three files; orchagent's ASIC sensors poller on (switched
// on by hand at 09:50, in the running CONFIG_DB only: nothing saved), so
// STATE_DB ASIC_TEMPERATURE_INFO holds the eight monitors and their
// maximum (85 °C); no helper installed; pmon's fancontrol with 0016's
// marker and without 0017's (pmon_sensorage "no").
const fixtureFanDie = "../../../docs/fixtures/sonic-igmp-202511.20261116-6c8eb1cf7/collect-fan-die.txt"

// fanSixFiles are the six inputs in the table's order: the five board
// sensors, then the helper's file.
const fanSixFiles = fanFiveFiles + "+" + fanDieFile

// dieRig is the capture with the edits a test names: "0017" stands for
// 0017's fancontrol installed in pmon (pmon_sensorage "yes"; no capture
// shows it yet), "20" for Clint's floor.
func dieRig(t *testing.T, edits ...string) *controlRig {
	t.Helper()
	var pre []func(*FixtureRunner)
	for _, e := range edits {
		if e == "0017" {
			pre = append(pre, func(fr *FixtureRunner) {
				fr.Fixture = strings.Replace(fr.Fixture, `"pmon_sensorage": "no"`, `"pmon_sensorage": "yes"`, 1)
			})
		}
	}
	r := rig20261106(t, fixtureFanDie, pre...)
	for _, e := range edits {
		switch e {
		case "0017":
		case "20":
			if err := r.c.SetFanOptions(map[string]string{"fan_floor_quiet": "20"}); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("no edit %q", e)
		}
	}
	return r
}

// replaceIn changes the capture with a regexp, failing when nothing matches.
func replaceIn(t *testing.T, r *controlRig, re, with string) {
	t.Helper()
	rx := regexp.MustCompile(re)
	if !rx.MatchString(r.fr.Fixture) {
		t.Fatalf("the capture has no %s", re)
	}
	r.fr.Fixture = rx.ReplaceAllString(r.fr.Fixture, with)
}

// With 0017's marker the Quiet table has a sixth input, the helper's file:
// full at fan_die_full (100 unless set), the chip sensor's span under it,
// the same hysteresis, and an age of 30 s on it alone. The operator's die
// limit moves only the die's ramp; the operator's chip ramp moves its span.
func TestFanDieTable(t *testing.T) {
	for name, c := range map[string]struct {
		options          map[string]string
		mins, maxs, mpwm string
	}{
		"the driver's own":      {nil, "41+41+61+61+61+91", "50+50+70+70+70+100", "64"},
		"Clint's floor":         {map[string]string{"fan_floor_quiet": "20"}, "41+41+61+61+61+91", "50+50+70+70+70+100", "51"},
		"the die full at 101":   {map[string]string{"fan_die_full": "101"}, "41+41+61+61+61+92", "50+50+70+70+70+101", "64"},
		"a chip ramp of 58-66":  {map[string]string{"fan_ramp_quiet": "58-66"}, "42+42+58+62+62+92", "50+50+66+70+70+100", "64"},
		"the die's lowest, 86":  {map[string]string{"fan_die_full": "86"}, "41+41+61+61+61+77", "50+50+70+70+70+86", "64"},
		"the die's highest 105": {map[string]string{"fan_die_full": "105 C"}, "41+41+61+61+61+96", "50+50+70+70+70+105", "64"},
	} {
		r := dieRig(t, "0017")
		if err := r.c.SetFanOptions(c.options); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		fanCollect(t, r)
		fl := fanSection(t, r).plan(r.c.FanSet).floors[devicemodel.FanModeQuiet]
		want := fanFloor{"FCTEMPS": fanSixFiles, "MINTEMP": c.mins, "MAXTEMP": c.maxs, "THYST": "1+1+1+1+1+2", "MAXAGE": "0+0+0+0+0+30", "MINSTOP": c.mpwm, "MINPWM": c.mpwm}
		if fl.String() != want.String() {
			t.Errorf("%s:\n got %s\nwant %s", name, fl, want)
		}
		if strings.Contains(r.log.String(), "without the switch chip's own temperature") {
			t.Errorf("%s: a fallback logged: %s", name, r.log)
		}
	}
}

// fan_die_full is whole degrees from 86 to 105: anything else refuses the
// device's start with the reason, and nothing assumes 100 but the default.
func TestFanDieOption(t *testing.T) {
	for _, v := range []string{"85", "106", "0", "-95", "95.5", "ninety", "95F"} {
		c := NewCollector(nil)
		err := c.SetFanOptions(map[string]string{"fan_die_full": v})
		if err == nil || !strings.Contains(err.Error(), "fan_die_full must be whole degrees C from 86 to 105") {
			t.Errorf("fan_die_full %q: %v", v, err)
		}
	}
	for v, want := range map[string]int{"": 0, "86": 86, "95": 95, " 101 ": 101, "105C": 105} {
		c := NewCollector(nil)
		if err := c.SetFanOptions(map[string]string{"fan_die_full": v}); err != nil {
			t.Errorf("fan_die_full %q: %v", v, err)
			continue
		}
		if got := c.FanSet[devicemodel.FanModeQuiet].Die; got != want {
			t.Errorf("fan_die_full %q: Die %d, want %d", v, got, want)
		}
	}
	// With the floor set too, both stay.
	c := NewCollector(nil)
	if err := c.SetFanOptions(map[string]string{"fan_die_full": "101", "fan_floor_quiet": "20"}); err != nil {
		t.Fatal(err)
	}
	if o := c.FanSet[devicemodel.FanModeQuiet]; o.Die != 101 || o.Pct != 20 {
		t.Errorf("Quiet's set %+v", o)
	}
}

// Without 0017's marker (the capture as taken), without the chip's monitors
// in STATE_DB (another SAI; the capture with asic_monitors 0) and from a
// collector that did not read them (the 11-26 capture), Quiet is the five
// board sensors' table as before, each logged once; nothing of the die's
// is written, and the switch on that table reads Quiet.
func TestFanDieFallbacks(t *testing.T) {
	for name, c := range map[string]struct {
		path  string
		edit  func(*testing.T, *controlRig)
		why   string
		floor string
	}{
		"no 0017": {fixtureFanDie, nil, "pmon's fancontrol has no SENSORAGE=1 (an image without kit patch 0017), so it could not tell a stale reading from a fresh one", "20"},
		"no monitors": {fixtureFanDie, func(t *testing.T, r *controlRig) {
			replaceIn(t, r, `"pmon_sensorage": "no"`, `"pmon_sensorage": "yes"`)
			replaceIn(t, r, `"asic_monitors": 8`, `"asic_monitors": 0`)
		}, "STATE_DB ASIC_TEMPERATURE_INFO has no temperature_N fields (a SAI that reports no die monitors)", "20"},
		"an older collector": {fixtureFanMulti, nil, "the collector did not read STATE_DB ASIC_TEMPERATURE_INFO (an older collect.py)", "20"},
	} {
		r := rig20261106(t, c.path)
		if c.edit != nil {
			c.edit(t, r)
		}
		if err := r.c.SetFanOptions(map[string]string{"fan_floor_quiet": c.floor}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if sys := fanCollect(t, r); sys.FanMode != devicemodel.FanModeQuiet {
				t.Fatalf("%s: the five-sensor table reads %q", name, sys.FanMode)
			}
		}
		if n := strings.Count(r.log.String(), "Quiet follows the board sensors without the switch chip's own temperature: "+c.why); n != 1 {
			t.Errorf("%s: the fallback logged %d times: %s", name, n, r.log)
		}
		// The driver's own floor: the five-sensor table written, nothing else.
		if err := r.c.SetFanOptions(nil); err != nil {
			t.Fatal(err)
		}
		fanCollect(t, r)
		if err := r.c.ApplyFanMode(context.Background(), devicemodel.FanModeQuiet); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		s := r.fr.FanScripts[0]
		if !strings.Contains(s, `vals = {"FCTEMPS":"`+fanFiveFiles+`","MAXTEMP":"50+50+70+70+70","MINPWM":"64","MINSTOP":"64","MINTEMP":"41+41+61+61+61","THYST":"1+1+1+1+1"}`) ||
			strings.Contains(s, "asic-temp") || strings.Contains(s, "ASIC_SENSORS") || strings.Contains(s, "SENSORAGE") || strings.Contains(s, "config save") {
			t.Errorf("%s: the five-sensor write: %s", name, s)
		}
	}
}

// The first Quiet with the die, on the switch as captured (poller on in the
// running config only, no helper): one script installs the helper and its
// unit, saves the running poller, starts the helper, checks the board
// sensors, waits for pmon to read a fresh die reading, checks both markers
// and writes the six-input table; the next collects read Quiet and nothing
// is written again. The save runs under the switch's write lock.
func TestFanDieFirstWrite(t *testing.T) {
	r := dieRig(t, "0017", "20")
	if sys := fanCollect(t, r); sys.FanMode != "" {
		t.Fatalf("the five-sensor table under a six-input plan reads %q", sys.FanMode)
	}
	ctx := context.Background()
	if err := r.c.ApplyFanMode(ctx, devicemodel.FanModeQuiet); err != nil {
		t.Fatal(err)
	}
	if got := r.fr.Recorded(); len(got) != 1 || got[0] != fanCommand {
		t.Fatalf("commands %q, want one %q", got, fanCommand)
	}
	script := r.fr.FanScripts[0]
	order := -1
	want := []string{
		`sudo install -D -m 0755 "$t" ` + asicTempPath,
		`sudo install -D -m 0644 "$t" ` + asicTempUnitPath,
		"sudo systemctl daemon-reload",
		"sudo systemctl enable disunified-asic-temp >/dev/null 2>&1",
		"sudo config save -y >/dev/null",
		"sudo systemctl restart disunified-asic-temp",
		`src="$d/fancontrol-F2B"`,
	}
	for _, f := range strings.Split(fanFiveFiles, "+") {
		want = append(want, `docker exec pmon sh -c 't=$(cat `+f+`) && [ "$t" -gt 0 ]' || {`)
	}
	want = append(want,
		`docker exec pmon grep -q '^SENSORAGE=1$' /usr/sbin/fancontrol || {`,
		`for i in $(seq 40); do if docker exec pmon sh -c 'set -- $(cat `+fanDieFile+` 2>/dev/null) && [ "$2" -gt 0 ] && [ $(( $(date +%s) - $1 )) -le 30 ]'`,
		`docker exec pmon grep -q '^MULTISENSOR=1$' /usr/sbin/fancontrol || {`,
		`vals = {"FCTEMPS":"`+fanSixFiles+`","MAXAGE":"0+0+0+0+0+30","MAXTEMP":"50+50+70+70+70+100","MINPWM":"51","MINSTOP":"51","MINTEMP":"41+41+61+61+61+91","THYST":"1+1+1+1+1+2"}`,
		`docker exec pmon supervisorctl restart fancontrol`,
	)
	for _, w := range want {
		i := strings.Index(script, w)
		if i < 0 {
			t.Errorf("script lacks %q:\n%s", w, script)
		} else if i < order {
			t.Errorf("%q is out of order:\n%s", w, script)
		}
		order = i
	}
	if strings.Contains(script, "hset 'ASIC_SENSORS") {
		t.Errorf("a running poller was written again:\n%s", script)
	}
	if strings.Contains(script, `'t=$(cat `+fanDieFile) {
		t.Errorf("the die's two-line file checked as a board sensor:\n%s", script)
	}
	if r.fr.DieSaves != 1 {
		t.Errorf("%d config saves", r.fr.DieSaves)
	}
	for _, w := range []string{
		"sonic fan mode quiet: the switch chip's temperature input: " + asicTempPath + ", " + asicTempUnitPath + ", ASIC_SENSORS|ASIC_SENSORS_POLLER_INTERVAL interval 10 in the saved config, ASIC_SENSORS|ASIC_SENSORS_POLLER_STATUS admin_status enable in the saved config, disunified-asic-temp running",
		"sonic fan mode quiet: fancontrol-F2B FCTEMPS " + fanSixFiles + " MINTEMP 41+41+61+61+61+91 MAXTEMP 50+50+70+70+70+100 THYST 1+1+1+1+1+2 MAXAGE 0+0+0+0+0+30 MINSTOP 51 MINPWM 51 on every PWM",
	} {
		if !strings.Contains(r.log.String(), w) {
			t.Errorf("log lacks %q: %s", w, r.log)
		}
	}
	for i := 0; i < 2; i++ {
		if sys := fanCollect(t, r); sys.FanMode != devicemodel.FanModeQuiet {
			t.Fatalf("after the write the switch reads %q; log: %s", sys.FanMode, r.log)
		}
	}
	sec := sections(r.fr.Fixture)["fancontrol"]
	for _, w := range []string{`"saved":{"admin_status":"enable","interval":"10"}`, `"service":"active"`, `"file":["1795799397","85000"]`} {
		if !strings.Contains(sec, w) {
			t.Errorf("the switch lacks %s: %s", w, sec)
		}
	}
}

// The poller off by hand, or never on (a fresh image: no ASIC_SENSORS rows):
// the interval goes first, then the status, then the save; the helper is
// restarted, and with no reading the table is not written: the error says
// so and the files stay as they were.
func TestFanDiePollerWrites(t *testing.T) {
	r := dieRig(t, "0017", "20")
	replaceIn(t, r, `"asic_poller": \{[^}]*\}, "saved": \{\}\}`, `"asic_poller": {"running": {}, "saved": {}}`)
	replaceIn(t, r, `"ASIC_TEMPERATURE_INFO": \{[^}]*\}`, `"ASIC_TEMPERATURE_INFO": {"average_temperature": "0", "maximum_temperature": "0", "temperature_0": "0", "temperature_1": "0", "temperature_2": "0", "temperature_3": "0", "temperature_4": "0", "temperature_5": "0", "temperature_6": "0", "temperature_7": "0"}`)
	fanCollect(t, r)
	before := sections(r.fr.Fixture)["fancontrol"]
	err := r.c.ApplyFanMode(context.Background(), devicemodel.FanModeQuiet)
	if err == nil || !strings.Contains(err.Error(), "no fresh switch chip temperature") {
		t.Fatalf("a poller with no reading yet: %v", err)
	}
	s := r.fr.FanScripts[0]
	iv := strings.Index(s, "sudo sonic-db-cli CONFIG_DB hset 'ASIC_SENSORS|ASIC_SENSORS_POLLER_INTERVAL' interval 10 >/dev/null")
	st := strings.Index(s, "sudo sonic-db-cli CONFIG_DB hset 'ASIC_SENSORS|ASIC_SENSORS_POLLER_STATUS' admin_status enable >/dev/null")
	sv := strings.Index(s, "sudo config save -y >/dev/null")
	if iv < 0 || st < iv || sv < st {
		t.Errorf("the poller's writes out of order or missing:\n%s", s)
	}
	after := sections(r.fr.Fixture)["fancontrol"]
	for _, k := range []string{`"fancontrol-F2B": {"FCTEMPS": "` + fanFiveFiles + `"`, `"MINTEMP": "41+41+61+61+61"`} {
		if !strings.Contains(after, k) {
			t.Errorf("the refused write changed the table: %s", after)
		}
	}
	if before == after {
		t.Error("the poller and the helper steps left no trace")
	}
}

// After the first write, what can go missing on the switch reads as no mode
// and is put back by the die's steps alone (fanDieCommand): fancontrol is
// not restarted and the table not rewritten. A poller saved off but running
// is saved; one turned off by hand is set and saved.
func TestFanDieRepairs(t *testing.T) {
	for name, c := range map[string]struct {
		re, with string
		want     []string
		save     bool
	}{
		"the helper stopped": {`"service":"active"`, `"service":"inactive"`, []string{"sudo systemctl restart disunified-asic-temp"}, false},
		"a stale reading":    {`"file":\["1795799397","85000"\]`, `"file":["1795799366","85000"]`, []string{"sudo systemctl restart disunified-asic-temp"}, false},
		"a future reading":   {`"file":\["1795799397","85000"\]`, `"file":["1795799428","85000"]`, []string{"sudo systemctl restart disunified-asic-temp"}, false},
		"a zero reading":     {`"file":\["1795799397","85000"\]`, `"file":["1795799397","0"]`, []string{"sudo systemctl restart disunified-asic-temp"}, false},
		"no file":            {`"file":\["1795799397","85000"\]`, `"file":null`, []string{"sudo systemctl restart disunified-asic-temp"}, false},
		"an older helper":    {`("files":\{"/etc/systemd/system/disunified-asic-temp.service":"[0-9a-f]+","/usr/local/sbin/disunified-asic-temp":")[0-9a-f]+`, "${1}0123", []string{`sudo install -D -m 0755 "$t" ` + asicTempPath, "sudo systemctl restart disunified-asic-temp"}, false},
		"the poller off by hand": {`"running":\{"admin_status":"enable"`, `"running":{"admin_status":"disable"`,
			[]string{"hset 'ASIC_SENSORS|ASIC_SENSORS_POLLER_STATUS' admin_status enable", "sudo config save -y"}, true},
		"the saved poller lost": {`"saved":\{"admin_status":"enable","interval":"10"\}`, `"saved":{}`, []string{"sudo config save -y"}, true},
	} {
		r := dieRig(t, "0017", "20")
		fanCollect(t, r)
		ctx := context.Background()
		if err := r.c.ApplyFanMode(ctx, devicemodel.FanModeQuiet); err != nil {
			t.Fatal(err)
		}
		if sys := fanCollect(t, r); sys.FanMode != devicemodel.FanModeQuiet {
			t.Fatalf("%s: before: %q", name, sys.FanMode)
		}
		saves := r.fr.DieSaves
		replaceIn(t, r, c.re, c.with)
		if sys := fanCollect(t, r); sys.FanMode != "" {
			t.Fatalf("%s: a switch with the die's input missing reads %q", name, sys.FanMode)
		}
		if !strings.Contains(r.log.String(), "fan mode quiet: the switch chip's temperature input lacks") {
			t.Errorf("%s: log: %s", name, r.log)
		}
		if err := r.c.ApplyFanMode(ctx, devicemodel.FanModeQuiet); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(r.fr.FanScripts) != 1 || len(r.fr.DieScripts) != 1 {
			t.Fatalf("%s: %d fan scripts, %d die scripts, want 1 and 1", name, len(r.fr.FanScripts), len(r.fr.DieScripts))
		}
		s := r.fr.DieScripts[0]
		for _, w := range c.want {
			if !strings.Contains(s, w) {
				t.Errorf("%s: the repair lacks %q:\n%s", name, w, s)
			}
		}
		if strings.Contains(s, "fancontrol") || (r.fr.DieSaves > saves) != c.save {
			t.Errorf("%s: the repair (saves %d -> %d):\n%s", name, saves, r.fr.DieSaves, s)
		}
		if sys := fanCollect(t, r); sys.FanMode != devicemodel.FanModeQuiet {
			t.Errorf("%s: after the repair: %q", name, sys.FanMode)
		}
	}
}

// 0017's marker gone under the six-input table (0016's script put back by
// hand; a pmon re-created from an image with neither falls back to the chip
// table instead): 0016 ignores MAXAGE and reads the die's file as a board
// sensor, whose first line is the time -- millions of degrees, so the fans
// run full meanwhile. The plan falls back to the five sensors, the write
// drops the MAXAGE line, and the switch reads Quiet after.
func TestFanDieMarkerLost(t *testing.T) {
	r := dieRig(t, "0017", "20")
	fanCollect(t, r)
	ctx := context.Background()
	if err := r.c.ApplyFanMode(ctx, devicemodel.FanModeQuiet); err != nil {
		t.Fatal(err)
	}
	replaceIn(t, r, `"pmon_sensorage": "yes"`, `"pmon_sensorage": "no"`)
	if sys := fanCollect(t, r); sys.FanMode != "" {
		t.Fatalf("the six-input table without the marker reads %q", sys.FanMode)
	}
	if err := r.c.ApplyFanMode(ctx, devicemodel.FanModeQuiet); err != nil {
		t.Fatal(err)
	}
	s := r.fr.FanScripts[1]
	if !strings.Contains(s, `vals = {"FCTEMPS":"`+fanFiveFiles+`","MAXAGE":"","MAXTEMP":"50+50+70+70+70",`) || strings.Contains(s, "SENSORAGE") || strings.Contains(s, "asic-temp") {
		t.Errorf("the fallback write: %s", s)
	}
	if sys := fanCollect(t, r); sys.FanMode != devicemodel.FanModeQuiet {
		t.Errorf("after the fallback write: %q", sys.FanMode)
	}
	if strings.Contains(sections(r.fr.Fixture)["fancontrol"], "MAXAGE") {
		t.Error("a MAXAGE line left behind")
	}
}
