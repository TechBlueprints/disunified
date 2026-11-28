package sonic

import (
	"context"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// Three captures of the DX010's fancontrol section:
//
//   - fixtureFan, 2026-11-07: the collector of that day, which did not
//     read the sensor (FCTEMPS) or the hysteresis (THYST) lines; all three
//     files at patch 0012's 20 % floor.
//   - fixtureFanIntake, 2026-11-25: the collector of that day on the table
//     Quiet wrote until then -- every PWM on the intake sensor, the floor
//     of 25 % up to 35 °C there -- under which the sensor beside the
//     switch chip read 68 °C with the rack warm. No sensor's high limit
//     and no word on pmon's fancontrol: both were first read on 11-26.
//   - fixtureFanLimits, 2026-11-26: today's collector on the chip-only
//     Quiet table of 11-25 (61-68 °C) at Clint's 20 % floor, after kit
//     patch 0015 was installed by hand: the five board sensors' limits
//     read 50, 50, 70, 70, 70 °C, and pmon's fancontrol is the image's own
//     (pmon_multisensor "no": 0016 is not installed). The fallback's
//     capture.
//   - fixtureFanMulti, 2026-11-26 12:31 MST: the same switch after 0016's
//     fancontrol was installed in pmon (pmon_multisensor "yes") and a
//     bridge from this driver wrote the five-sensor Quiet table at Clint's
//     20 % floor (PWM 51) into all three files; the PWMs on 51.
const (
	fixtureFan       = "../../../docs/fixtures/sonic-igmp-202511.20261106-f2e25f54c/collect-fan.txt"
	fixtureFanIntake = "../../../docs/fixtures/sonic-igmp-202511.20261116-6c8eb1cf7/collect-fan-intake.txt"
	fixtureFanLimits = "../../../docs/fixtures/sonic-igmp-202511.20261116-6c8eb1cf7/collect-fan-limits.txt"
	fixtureFanMulti  = "../../../docs/fixtures/sonic-igmp-202511.20261116-6c8eb1cf7/collect-fan-multi.txt"
)

const (
	fanIntakeFile = "/sys/bus/i2c/devices/5-0048/hwmon/hwmon*/temp1_input"
	fanChipFile   = "/sys/bus/i2c/devices/7-004a/hwmon/hwmon*/temp1_input"
	// The five board sensors in the table's order: front-panel 1 and 2,
	// the chip's, rear-panel 1 and 2.
	fanFiveFiles = "/sys/bus/i2c/devices/5-0048/hwmon/hwmon*/temp1_input+/sys/bus/i2c/devices/6-0049/hwmon/hwmon*/temp1_input+" + fanChipFile + "+/sys/bus/i2c/devices/14-0048/hwmon/hwmon*/temp1_input+/sys/bus/i2c/devices/15-004e/hwmon/hwmon*/temp1_input"
)

var both = []devicemodel.FanMode{devicemodel.FanModeDefault, devicemodel.FanModeQuiet}

// setLimit changes one sensor's read limit in the capture ("" removes it).
func setLimit(t *testing.T, r *controlRig, dev, v string) {
	t.Helper()
	rx := regexp.MustCompile(`"` + regexp.QuoteMeta(dev) + `": "\d+"(, )?`)
	if !rx.MatchString(r.fr.Fixture) {
		t.Fatalf("no limit for %s in the capture", dev)
	}
	if v == "" {
		r.fr.Fixture = rx.ReplaceAllString(r.fr.Fixture, "")
		r.fr.Fixture = strings.Replace(r.fr.Fixture, `, }`, `}`, 1)
		return
	}
	r.fr.Fixture = rx.ReplaceAllString(r.fr.Fixture, `"`+dev+`": "`+v+`"$1`)
}

func fanCollect(t *testing.T, r *controlRig) devicemodel.System {
	t.Helper()
	snap, err := r.c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snap.System
}

func fanSection(t *testing.T, r *controlRig) *fanState {
	t.Helper()
	fs := parseFan(sections(r.fr.Fixture)["fancontrol"])
	if fs == nil {
		t.Fatal("no fancontrol section")
	}
	return fs
}

func fanTableLines(sensor, start, full, hyst, pwm string) fanFloor {
	return fanFloor{"FCTEMPS": sensor, "MINTEMP": start, "MAXTEMP": full, "THYST": hyst, "MINSTOP": pwm, "MINPWM": pwm}
}

// The 11-26 capture as the collector reads it: the switch's own lines (the
// chip table at 61-68 and PWM 51), each sensor's limit, and pmon's
// fancontrol without the marker. Both modes are offered and neither is the
// switch's: the driver's Quiet is full at the chip sensor's limit now. The
// two older captures have no limits, so Quiet is refused, with the reason
// logged once; Default is still offered. Neither is a mode. The capture
// after 0016 reads Quiet under Clint's 20 % floor.
func TestFanModeReadBack(t *testing.T) {
	r := rig20261106(t, fixtureFanLimits)
	fs := fanSection(t, r)
	for _, n := range []string{"fancontrol", "fancontrol-F2B", "pmon"} {
		f := fs.Files[n]
		if f["FCTEMPS"] != fanChipFile || f["MINTEMP"] != "61" || f["MAXTEMP"] != "68" || f["THYST"] != "1" || f["MINPWM"] != "51" || f["MINSTOP"] != "51" {
			t.Errorf("%s: %v", n, f)
		}
	}
	if fs.Multi != "no" {
		t.Errorf("pmon_multisensor %q", fs.Multi)
	}
	for dev, want := range map[string]int{"5-0048": 50, "6-0049": 50, "7-004a": 70, "14-0048": 70, "15-004e": 70} {
		if got, err := fs.limit(dev); err != nil || got != want {
			t.Errorf("%s's limit %d, %v; want %d", dev, got, err, want)
		}
	}
	if sys := fanCollect(t, r); !slices.Equal(sys.FanModes, both) || sys.FanMode != "" {
		t.Fatalf("FanModes %v FanMode %q, want %v and no mode", sys.FanModes, sys.FanMode, both)
	}
	// After 0016 and the bridge's write: the five-sensor table at Clint's
	// 20 % floor in all three files reads as Quiet with that floor set, and
	// as no mode on the driver's own 25 %.
	r = rig20261106(t, fixtureFanMulti)
	if fs := fanSection(t, r); fs.Multi != "yes" || fs.Files["pmon"]["MINTEMP"] != "41+41+61+61+61" || fs.Files["pmon"]["FCTEMPS"] != fanFiveFiles {
		t.Errorf("the 0016 capture: %q %v", fs.Multi, fs.Files["pmon"])
	}
	if sys := fanCollect(t, r); sys.FanMode != "" {
		t.Errorf("the switch on 20 %% reads %q on the driver's 25 %%", sys.FanMode)
	}
	r.c.FanSet = map[devicemodel.FanMode]fanSet{devicemodel.FanModeQuiet: {Pct: 20}}
	if sys := fanCollect(t, r); sys.FanMode != devicemodel.FanModeQuiet {
		t.Errorf("the switch with fan_floor_quiet 20 reads %q", sys.FanMode)
	}
	if strings.Contains(r.log.String(), "fan mode quiet not offered") || strings.Contains(r.log.String(), "high limit reads") || strings.Contains(r.log.String(), "one sensor per PWM") {
		t.Errorf("the 0016 capture logged: %s", r.log)
	}
	for _, path := range []string{fixtureFanIntake, fixtureFan} {
		r := rig20261106(t, path)
		for i := 0; i < 2; i++ {
			if sys := fanCollect(t, r); !slices.Equal(sys.FanModes, []devicemodel.FanMode{devicemodel.FanModeDefault}) || sys.FanMode != "" {
				t.Fatalf("%s: FanModes %v FanMode %q, want Default alone and no mode", path, sys.FanModes, sys.FanMode)
			}
		}
		if n := strings.Count(r.log.String(), "fan mode quiet not offered: the high limit (temp1_max) of 7-004a could not be read"); n != 1 {
			t.Errorf("%s: the refusal logged %d times: %s", path, n, r.log)
		}
		if err := r.c.ApplyFanMode(context.Background(), devicemodel.FanModeQuiet); err == nil || !strings.Contains(err.Error(), "temp1_max") || len(r.fr.Recorded()) != 0 {
			t.Errorf("%s: Quiet applied: %v, commands %q", path, err, r.fr.Recorded())
		}
	}
}

// The tables. Default is the stock one on the intake sensor (26 to 45 °C,
// 35 %, hysteresis 3). Quiet on 0016's fancontrol follows the five board
// sensors, each full at its read limit and each ramp the chip sensor's
// span (61 to its 70: 9 °C): 41-50, 41-50, 61-70, 61-70, 61-70 at 25 %,
// hysteresis 1. Without the marker it is the chip sensor alone, 61-70, and
// says so once. An operator's floor and ramp move them: 58-66 is a span of
// 8, so the others run 42-50 and 62-70. A percentage is fancontrol's 0-255
// value rounded to the nearest.
func TestFanFloors(t *testing.T) {
	for pct, pwm := range map[int]string{20: "51", 25: "64", 30: "77", 35: "89", 100: "255"} {
		if got := fanPWM(pct); got != pwm {
			t.Errorf("%d %% = PWM %s, want %s", pct, got, pwm)
		}
	}
	single := fanSection(t, rig20261106(t, fixtureFanLimits))
	multi := fanSection(t, rig20261106(t, fixtureFanMulti))
	stock := fanTableLines(fanIntakeFile, "26", "45", "3", "89")
	for name, c := range map[string]struct {
		fs    *fanState
		set   map[devicemodel.FanMode]fanSet
		def   fanFloor
		quiet fanFloor
	}{
		"single, driver's": {single, nil, stock, fanTableLines(fanChipFile, "61", "70", "1", "64")},
		"multi, driver's":  {multi, nil, stock, fanTableLines(fanFiveFiles, "41+41+61+61+61", "50+50+70+70+70", "1+1+1+1+1", "64")},
		"single, operator's": {single, map[devicemodel.FanMode]fanSet{devicemodel.FanModeDefault: {Pct: 40}, devicemodel.FanModeQuiet: {Pct: 30, Start: 58, Full: 66}},
			fanTableLines(fanIntakeFile, "26", "45", "3", "102"), fanTableLines(fanChipFile, "58", "66", "1", "77")},
		"multi, operator's": {multi, map[devicemodel.FanMode]fanSet{devicemodel.FanModeQuiet: {Pct: 20, Start: 58, Full: 66}},
			stock, fanTableLines(fanFiveFiles, "42+42+58+62+62", "50+50+66+70+70", "1+1+1+1+1", "51")},
		"multi, operator's full at the limit": {multi, map[devicemodel.FanMode]fanSet{devicemodel.FanModeQuiet: {Start: 63, Full: 70}},
			stock, fanTableLines(fanFiveFiles, "43+43+63+63+63", "50+50+70+70+70", "1+1+1+1+1", "64")},
	} {
		p := c.fs.plan(c.set)
		if !maps.Equal(p.floors[devicemodel.FanModeDefault], c.def) || !maps.Equal(p.floors[devicemodel.FanModeQuiet], c.quiet) || len(p.refused) != 0 {
			t.Errorf("%s: %v, refused %v", name, p.floors, p.refused)
		}
		_, noted := p.notes["fan-single"]
		if noted != (c.fs == single) {
			t.Errorf("%s: notes %v", name, p.notes)
		}
	}
	for v, want := range map[string]int{"": 0, "25": 25, " 30% ": 30, "20": 20, "100": 100} {
		if n, err := fanFloorOption("fan_floor_quiet", v); err != nil || n != want {
			t.Errorf("option %q: %d, %v", v, n, err)
		}
	}
	for _, v := range []string{"19", "15", "101", "quiet", "25.5", "-30"} {
		if _, err := fanFloorOption("fan_floor_quiet", v); err == nil || !strings.Contains(err.Error(), "fan_floor_quiet must be a percentage from 20 to 100") {
			t.Errorf("option %q accepted: %v", v, err)
		}
	}
	for v, want := range map[string][2]int{"": {0, 0}, "61-68": {61, 68}, " 58 - 66 ": {58, 66}, "40-45": {40, 45}, "61-70": {61, 70}, "62-70": {62, 70}, "61-69": {61, 69}} {
		if start, full, err := fanRampOption("fan_ramp_quiet", devicemodel.FanModeQuiet, v); err != nil || [2]int{start, full} != want {
			t.Errorf("ramp %q: %d-%d, %v", v, start, full, err)
		}
	}
	// Full speed past the chip sensor's 70 °C limit, a start under the
	// table's lowest, a ramp too steep, and what is not two whole numbers.
	for _, v := range []string{"61-71", "66-72", "39-60", "66-70", "68-61", "61", "61-68.5", "warm"} {
		want := "fan_ramp_quiet must start at 40 C or above, reach full speed by 70 C and span 5 C or more"
		if strings.Count(v, "-") != 1 || strings.ContainsAny(v, ".w") {
			want = "fan_ramp_quiet must be <start>-<full> in whole degrees C"
		}
		if _, _, err := fanRampOption("fan_ramp_quiet", devicemodel.FanModeQuiet, v); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ramp %q accepted: %v", v, err)
		}
	}
	// The intake's own limits for Default.
	if start, full, err := fanRampOption("fan_ramp_default", devicemodel.FanModeDefault, "30-45"); err != nil || start != 30 || full != 45 {
		t.Errorf("default ramp: %d-%d, %v", start, full, err)
	}
	if _, _, err := fanRampOption("fan_ramp_default", devicemodel.FanModeDefault, "61-68"); err == nil {
		t.Error("a chip ramp accepted for the intake sensor")
	}
}

// A limit the switch reads is the one the ramp ends at, whatever the
// platform's table says: rear-panel sensor 1 back on the 50 °C of the
// sensors.conf collision (issue #6) runs 41-50 too, said once. A limit
// that cannot be read, reads zero, or leaves the chip sensor no ramp
// refuses Quiet with the reason, once; so does an operator's full speed
// past the read limit. Default is offered throughout and nothing is
// written for Quiet.
func TestFanLimits(t *testing.T) {
	r := rig20261106(t, fixtureFanMulti)
	setLimit(t, r, "14-0048", "50000")
	for i := 0; i < 2; i++ {
		fanCollect(t, r)
	}
	got := fanSection(t, r).plan(nil).floors[devicemodel.FanModeQuiet]
	if got["MINTEMP"] != "41+41+61+41+61" || got["MAXTEMP"] != "50+50+70+50+70" {
		t.Errorf("Quiet with rear-panel sensor 1 at 50: %v", got)
	}
	if n := strings.Count(r.log.String(), "fan sensor 14-0048's high limit reads 50 C, the platform's table says 70 C; Quiet goes to full speed at the 50 C the policy acts on (a 0x48 sensor on a 50 C limit is the platform sensors.conf collision of issue #6"); n != 1 {
		t.Errorf("the limit noted %d times: %s", n, r.log)
	}
	// A half degree is rounded down: full speed is never past the limit.
	setLimit(t, r, "14-0048", "69500")
	if got := fanSection(t, r).plan(nil).floors[devicemodel.FanModeQuiet]; got["MAXTEMP"] != "50+50+70+69+70" || got["MINTEMP"] != "41+41+61+60+61" {
		t.Errorf("Quiet with rear-panel sensor 1 at 69.5: %v", got)
	}

	for name, c := range map[string]struct {
		dev, v string
		set    fanSet
		why    string
		multi  bool
	}{
		"a rear sensor's limit missing": {"15-004e", "", fanSet{}, "the high limit (temp1_max) of 15-004e could not be read", true},
		"the chip's limit at zero":      {"7-004a", "0", fanSet{}, `the high limit (temp1_max) of 7-004a reads "0"`, false},
		"the chip's limit under start":  {"7-004a", "58000", fanSet{}, "7-004a's high limit of 58 C leaves a ramp from 61 C of -3 C, under 5 C", false},
		"the chip's limit too close":    {"7-004a", "64000", fanSet{}, "7-004a's high limit of 64 C leaves a ramp from 61 C of 3 C, under 5 C", true},
		"the operator's full past it":   {"7-004a", "68000", fanSet{Start: 61, Full: 70}, "fan_ramp_quiet reaches full speed at 70 C, past 7-004a's high limit of 68 C", true},
	} {
		path := fixtureFanLimits
		if c.multi {
			path = fixtureFanMulti
		}
		r := rig20261106(t, path)
		setLimit(t, r, c.dev, c.v)
		if c.set.Start != 0 {
			r.c.FanSet = map[devicemodel.FanMode]fanSet{devicemodel.FanModeQuiet: c.set}
		}
		for i := 0; i < 2; i++ {
			if sys := fanCollect(t, r); !slices.Equal(sys.FanModes, []devicemodel.FanMode{devicemodel.FanModeDefault}) {
				t.Fatalf("%s: FanModes %v", name, sys.FanModes)
			}
		}
		if n := strings.Count(r.log.String(), "fan mode quiet not offered: "+c.why); n != 1 {
			t.Errorf("%s: the refusal logged %d times: %s", name, n, r.log)
		}
		if err := r.c.ApplyFanMode(context.Background(), devicemodel.FanModeQuiet); err == nil || !strings.Contains(err.Error(), c.why) || len(r.fr.Recorded()) != 0 {
			t.Errorf("%s: %v, commands %q", name, err, r.fr.Recorded())
		}
		if err := r.c.ApplyFanMode(context.Background(), devicemodel.FanModeDefault); err != nil {
			t.Errorf("%s: Default: %v", name, err)
		}
	}
}

// Quiet on 0016's fancontrol writes the five-sensor table to the direction
// file -- the sensors, their ramps, their hysteresis and the floor on every
// PWM -- after checking that pmon reads each sensor and that its
// fancontrol takes several, copies it over fancontrol and into pmon,
// restarts only fancontrol and leaves one process; the next collect reads
// Quiet from all three. Default puts the stock table back, the intake
// sensor and its hysteresis included. An operator's floor or ramp no
// longer matches the switch and is written. None touches MINSTART or
// MAXPWM.
func TestFanModeApply(t *testing.T) {
	r := rig20261106(t, fixtureFanMulti)
	fanCollect(t, r)
	ctx := context.Background()
	if err := r.c.ApplyFanMode(ctx, devicemodel.FanModeQuiet); err != nil {
		t.Fatal(err)
	}
	if got := r.fr.Recorded(); len(got) != 1 || got[0] != fanCommand {
		t.Fatalf("commands %q, want one %q", got, fanCommand)
	}
	script := r.fr.FanScripts[0]
	order := -1
	want := []string{`d=/usr/share/sonic/device/x86_64-cel_seastone-r0`, `src="$d/fancontrol-F2B"`}
	for _, f := range strings.Split(fanFiveFiles, "+") {
		want = append(want, `docker exec pmon sh -c 't=$(cat `+f+`) && [ "$t" -gt 0 ]' || {`)
	}
	want = append(want,
		`docker exec pmon grep -q '^MULTISENSOR=1$' /usr/sbin/fancontrol || {`,
		`vals = {"FCTEMPS":"`+fanFiveFiles+`","MAXTEMP":"50+50+70+70+70","MINPWM":"64","MINSTOP":"64","MINTEMP":"41+41+61+61+61","THYST":"1+1+1+1+1"}`,
		`sudo cp "$src" "$d/fancontrol"`,
		`docker cp "$d/fancontrol" pmon:/etc/fancontrol`,
		`docker exec pmon supervisorctl restart fancontrol`,
		`docker exec -i pmon python3 - <<'DISUNIFIED_FANCONTROL_ONE'`,
		`if tops() != [own]:`,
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
	if strings.Contains(script, "restart pmon") || strings.Contains(script, "MINSTART") || strings.Contains(script, "MAXPWM") {
		t.Errorf("script touches more than the mode's lines:\n%s", script)
	}
	if !strings.Contains(r.log.String(), "sonic fan mode quiet: fancontrol-F2B FCTEMPS "+fanFiveFiles+" MINTEMP 41+41+61+61+61 MAXTEMP 50+50+70+70+70 THYST 1+1+1+1+1 MINSTOP 64 MINPWM 64 on every PWM") {
		t.Errorf("log: %s", r.log)
	}
	if sys := fanCollect(t, r); sys.FanMode != devicemodel.FanModeQuiet {
		t.Fatalf("after Quiet the switch reads %q", sys.FanMode)
	}
	sec := sections(r.fr.Fixture)["fancontrol"]
	if !strings.Contains(sec, `"MINSTART": "89"`) || !strings.Contains(sec, `"MAXPWM": "255"`) {
		t.Errorf("the rest of the table changed: %s", sec)
	}
	if err := r.c.ApplyFanMode(ctx, devicemodel.FanModeDefault); err != nil {
		t.Fatal(err)
	}
	if s := r.fr.FanScripts[1]; !strings.Contains(s, `vals = {"FCTEMPS":"`+fanIntakeFile+`","MAXTEMP":"45","MINPWM":"89","MINSTOP":"89","MINTEMP":"26","THYST":"3"}`) || strings.Contains(s, "MULTISENSOR") {
		t.Errorf("Default script: %s", s)
	}
	if sys := fanCollect(t, r); sys.FanMode != devicemodel.FanModeDefault {
		t.Fatalf("after Default the switch reads %q", sys.FanMode)
	}
	if err := r.c.ApplyFanMode(ctx, devicemodel.FanModeQuiet); err != nil {
		t.Fatal(err)
	}
	// The operator moves Quiet's floor, then its ramp: the switch no longer
	// matches, and the write carries the new one.
	for i, set := range []fanSet{{Pct: 30}, {Pct: 30, Start: 58, Full: 66}} {
		r.c.FanSet = map[devicemodel.FanMode]fanSet{devicemodel.FanModeQuiet: set}
		if sys := fanCollect(t, r); sys.FanMode != "" {
			t.Fatalf("%+v: a switch on the last table reads %q", set, sys.FanMode)
		}
		if err := r.c.ApplyFanMode(ctx, devicemodel.FanModeQuiet); err != nil {
			t.Fatal(err)
		}
		want := []string{`"MAXTEMP":"50+50+70+70+70","MINPWM":"77","MINSTOP":"77","MINTEMP":"41+41+61+61+61"`, `"MAXTEMP":"50+50+66+70+70","MINPWM":"77","MINSTOP":"77","MINTEMP":"42+42+58+62+62"`}[i]
		if !strings.Contains(r.fr.FanScripts[3+i], want) {
			t.Errorf("%+v script: %s", set, r.fr.FanScripts[3+i])
		}
		if sys := fanCollect(t, r); sys.FanMode != devicemodel.FanModeQuiet {
			t.Fatalf("%+v: after the write the switch reads %q", set, sys.FanMode)
		}
	}
}

// Without 0016 (the capture as taken), Quiet is the chip sensor alone,
// full at its 70 °C limit, said once; the write checks that one sensor and
// does not ask for the marker. And a switch whose pmon loses the marker
// between the collect and the write (a pmon re-created from an image
// without 0016; modelled by changing fixtureFanMulti's pmon_multisensor to
// "no", which no capture shows) refuses the five-sensor table, as the
// script does: nothing is written, and the next collect plans the chip
// table.
func TestFanModeWithoutMarker(t *testing.T) {
	r := rig20261106(t, fixtureFanLimits)
	for i := 0; i < 2; i++ {
		fanCollect(t, r)
	}
	if n := strings.Count(r.log.String(), "pmon's fancontrol follows one sensor per PWM (no MULTISENSOR=1: an image without kit patch 0016), so Quiet follows 7-004a alone, 61-70 C"); n != 1 {
		t.Errorf("the fallback logged %d times: %s", n, r.log)
	}
	ctx := context.Background()
	if err := r.c.ApplyFanMode(ctx, devicemodel.FanModeQuiet); err != nil {
		t.Fatal(err)
	}
	s := r.fr.FanScripts[0]
	if !strings.Contains(s, `vals = {"FCTEMPS":"`+fanChipFile+`","MAXTEMP":"70","MINPWM":"64","MINSTOP":"64","MINTEMP":"61","THYST":"1"}`) || strings.Contains(s, "MULTISENSOR") || strings.Count(s, "pmon cannot read the fan sensor") != 1 {
		t.Errorf("the chip table's script: %s", s)
	}
	if sys := fanCollect(t, r); sys.FanMode != devicemodel.FanModeQuiet {
		t.Fatalf("after Quiet the switch reads %q", sys.FanMode)
	}

	r = rig20261106(t, fixtureFanMulti)
	fanCollect(t, r)
	r.fr.Fixture = strings.Replace(r.fr.Fixture, `"pmon_multisensor": "yes"`, `"pmon_multisensor": "no"`, 1)
	before := sections(r.fr.Fixture)["fancontrol"]
	if err := r.c.ApplyFanMode(ctx, devicemodel.FanModeQuiet); err == nil || !strings.Contains(err.Error(), "no MULTISENSOR=1") {
		t.Fatalf("a five-sensor table on a stock fancontrol: %v", err)
	}
	if sections(r.fr.Fixture)["fancontrol"] != before {
		t.Error("a refused write changed the files")
	}
	fanCollect(t, r)
	if fl := fanSection(t, r).plan(r.c.FanSet).floors[devicemodel.FanModeQuiet]; fl["FCTEMPS"] != fanChipFile || fl["MAXTEMP"] != "70" {
		t.Errorf("the next collect plans %v", fl)
	}
}

// A file out of step with the other two -- pmon's running copy still on
// the chip sensor alone, the boot file with one sensor's limit moved, or
// fancontrol with another hysteresis on one sensor -- reads as no mode, so
// the loop writes the configured one again.
func TestFanModeOutOfStepReadsAsNone(t *testing.T) {
	for name, re := range map[string][2]string{
		"pmon on the chip sensor alone":       {`("pmon": \{"FCTEMPS": ")[^"]*`, "${1}" + fanChipFile},
		"boot file full at 68 on the chip":    {`("fancontrol-F2B": \{[^}]*"MAXTEMP": ")50\+50\+70`, "${1}50+50+68"},
		"fancontrol with hysteresis 3 on one": {`("fancontrol": \{[^}]*"THYST": ")1\+1\+1\+1\+1`, "${1}1+1+3+1+1"},
	} {
		r := rig20261106(t, fixtureFanMulti)
		fanCollect(t, r)
		if err := r.c.ApplyFanMode(context.Background(), devicemodel.FanModeQuiet); err != nil {
			t.Fatal(err)
		}
		if sys := fanCollect(t, r); sys.FanMode != devicemodel.FanModeQuiet {
			t.Fatalf("%s: after Quiet the switch reads %q", name, sys.FanMode)
		}
		rx := regexp.MustCompile(re[0])
		if !rx.MatchString(r.fr.Fixture) {
			t.Fatalf("%s: the section no longer has the line", name)
		}
		r.fr.Fixture = rx.ReplaceAllString(r.fr.Fixture, re[1])
		if sys := fanCollect(t, r); sys.FanMode != "" || !slices.Equal(sys.FanModes, both) {
			t.Errorf("%s: FanModes %v FanMode %q, want both offered and no mode", name, sys.FanModes, sys.FanMode)
		}
	}
}

// A B2F unit (nothing measured on one), the VS and an older capture without
// the section offer nothing; the B2F unit says why once.
func TestFanModeNotOffered(t *testing.T) {
	r := rig20261106(t, fixtureFan)
	r.fr.Fixture = strings.NewReplacer(`"airflow": "F2B"`, `"airflow": "B2F"`, `"fancontrol-F2B":`, `"fancontrol-B2F":`).Replace(r.fr.Fixture)
	for i := 0; i < 2; i++ {
		if sys := fanCollect(t, r); sys.FanModes != nil || sys.FanMode != "" {
			t.Fatalf("B2F: FanModes %v FanMode %q", sys.FanModes, sys.FanMode)
		}
	}
	if n := strings.Count(r.log.String(), "fan mode not offered: no measured fan floors for B2F airflow on x86_64-cel_seastone-r0"); n != 1 {
		t.Errorf("B2F refusal logged %d times: %s", n, r.log)
	}
	if err := r.c.ApplyFanMode(context.Background(), devicemodel.FanModeQuiet); err == nil || len(r.fr.Recorded()) != 0 {
		t.Errorf("ApplyFanMode on B2F: err %v, commands %q", err, r.fr.Recorded())
	}
	for _, path := range []string{fixture, fixture20261106} {
		r := rig20261106(t, path)
		if sys := fanCollect(t, r); sys.FanModes != nil || sys.FanMode != "" {
			t.Errorf("%s: FanModes %v FanMode %q", path, sys.FanModes, sys.FanMode)
		}
		if strings.Contains(r.log.String(), "fan mode") {
			t.Errorf("%s: a switch without the section logs nothing: %s", path, r.log)
		}
	}
}
