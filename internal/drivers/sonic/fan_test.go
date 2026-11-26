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

// Two captures of the DX010's fancontrol section, both from before Quiet
// followed the switch chip:
//
//   - fixtureFan, 2026-11-07: the collector of that day, which did not
//     read the sensor (FCTEMPS) or the hysteresis (THYST) lines; all three
//     files at patch 0012's 20 % floor.
//   - fixtureFanIntake, 2026-11-25: today's collector on the table Quiet
//     wrote until that day -- every PWM on the intake sensor, the floor of
//     25 % up to 35 °C there -- under which the sensor beside the switch
//     chip read 68 °C with the rack warm.
const (
	fixtureFan       = "../../../docs/fixtures/sonic-igmp-202511.20261106-f2e25f54c/collect-fan.txt"
	fixtureFanIntake = "../../../docs/fixtures/sonic-igmp-202511.20261116-6c8eb1cf7/collect-fan-intake.txt"
)

const (
	fanIntakeFile = "/sys/bus/i2c/devices/5-0048/hwmon/hwmon*/temp1_input"
	fanChipFile   = "/sys/bus/i2c/devices/7-004a/hwmon/hwmon*/temp1_input"
)

var both = []devicemodel.FanMode{devicemodel.FanModeDefault, devicemodel.FanModeQuiet}

func fanCollect(t *testing.T, r *controlRig) devicemodel.System {
	t.Helper()
	snap, err := r.c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snap.System
}

// Neither capture is a mode: the intake table with a 25 % floor was Quiet
// until 2026-11-25 and is none now, so the loop writes the configured
// mode; a section without the sensor line matches nothing. Both modes are
// offered, and nothing is logged.
func TestFanModeReadBack(t *testing.T) {
	for _, path := range []string{fixtureFanIntake, fixtureFan} {
		r := rig20261106(t, path)
		if sys := fanCollect(t, r); !slices.Equal(sys.FanModes, both) || sys.FanMode != "" {
			t.Fatalf("%s: FanModes %v FanMode %q, want %v and no mode", path, sys.FanModes, sys.FanMode, both)
		}
		if strings.Contains(r.log.String(), "fan mode not offered") {
			t.Errorf("%s: log: %s", path, r.log)
		}
	}
	// The intake capture's own lines, as the collector reads them now.
	fs := parseFan(sections(rig20261106(t, fixtureFanIntake).fr.Fixture)["fancontrol"])
	for _, n := range []string{"fancontrol", "fancontrol-F2B", "pmon"} {
		f := fs.Files[n]
		if f["FCTEMPS"] != fanIntakeFile || f["MINTEMP"] != "35" || f["MAXTEMP"] != "45" || f["THYST"] != "3" || f["MINPWM"] != "64" || f["MINSTOP"] != "64" {
			t.Errorf("%s: %v", n, f)
		}
	}
}

// The tables: Default is the stock one on the intake sensor (26 to 45 °C,
// 35 %, hysteresis 3), Quiet follows the board sensor beside the switch
// chip (25 % to 61 °C, full
// at 68 °C, hysteresis 1). Each floor is the operator's to set from 20 to
// 100 %, each ramp within its sensor's limits; a percentage is fancontrol's
// 0-255 value rounded to the nearest.
func TestFanFloors(t *testing.T) {
	for pct, pwm := range map[int]string{20: "51", 25: "64", 30: "77", 35: "89", 100: "255"} {
		if got := fanPWM(pct); got != pwm {
			t.Errorf("%d %% = PWM %s, want %s", pct, got, pwm)
		}
	}
	table := func(sensor, start, full, hyst, pwm string) fanFloor {
		return fanFloor{"FCTEMPS": sensor, "MINTEMP": start, "MAXTEMP": full, "THYST": hyst, "MINSTOP": pwm, "MINPWM": pwm}
	}
	fs := parseFan(sections(rig20261106(t, fixtureFanIntake).fr.Fixture)["fancontrol"])
	got := fs.floors(nil)
	if !maps.Equal(got[devicemodel.FanModeDefault], table(fanIntakeFile, "26", "45", "3", "89")) || !maps.Equal(got[devicemodel.FanModeQuiet], table(fanChipFile, "61", "68", "1", "64")) {
		t.Errorf("driver tables %v", got)
	}
	got = fs.floors(map[devicemodel.FanMode]fanSet{devicemodel.FanModeDefault: {Pct: 40}, devicemodel.FanModeQuiet: {Pct: 30, Start: 58, Full: 66}})
	if !maps.Equal(got[devicemodel.FanModeDefault], table(fanIntakeFile, "26", "45", "3", "102")) || !maps.Equal(got[devicemodel.FanModeQuiet], table(fanChipFile, "58", "66", "1", "77")) {
		t.Errorf("operator's tables %v", got)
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
	for v, want := range map[string][2]int{"": {0, 0}, "61-68": {61, 68}, " 58 - 66 ": {58, 66}, "40-45": {40, 45}} {
		if start, full, err := fanRampOption("fan_ramp_quiet", devicemodel.FanModeQuiet, v); err != nil || [2]int{start, full} != want {
			t.Errorf("ramp %q: %d-%d, %v", v, start, full, err)
		}
	}
	// Full speed only at or past the sensor's 70 °C threshold, a start under
	// the table's lowest, a ramp too steep, and what is not two whole
	// numbers.
	for _, v := range []string{"62-70", "61-69", "39-60", "64-68", "68-61", "61", "61-68.5", "warm"} {
		if _, _, err := fanRampOption("fan_ramp_quiet", devicemodel.FanModeQuiet, v); err == nil || !strings.Contains(err.Error(), "fan_ramp_quiet must") {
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

// Quiet writes the chip table to the direction file -- the sensor, the
// ramp, the hysteresis and the floor on every PWM -- after checking that
// pmon reads the sensor, copies it over fancontrol and into pmon, restarts
// only fancontrol and leaves one process; the next collect reads Quiet from
// all three. Default puts the stock table back, the intake sensor and its
// hysteresis included. An operator's floor or ramp no longer matches the
// switch and is written. None touches MINSTART or MAXPWM.
func TestFanModeApply(t *testing.T) {
	r := rig20261106(t, fixtureFanIntake)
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
	for _, want := range []string{
		`d=/usr/share/sonic/device/x86_64-cel_seastone-r0`,
		`src="$d/fancontrol-F2B"`,
		`docker exec pmon sh -c 't=$(cat ` + fanChipFile + `) && [ "$t" -gt 0 ]' || {`,
		`vals = {"FCTEMPS":"` + fanChipFile + `","MAXTEMP":"68","MINPWM":"64","MINSTOP":"64","MINTEMP":"61","THYST":"1"}`,
		`sudo cp "$src" "$d/fancontrol"`,
		`docker cp "$d/fancontrol" pmon:/etc/fancontrol`,
		`docker exec pmon supervisorctl restart fancontrol`,
		`docker exec -i pmon python3 - <<'DISUNIFIED_FANCONTROL_ONE'`,
		`if tops() != [own]:`,
	} {
		i := strings.Index(script, want)
		if i < 0 {
			t.Errorf("script lacks %q:\n%s", want, script)
		} else if i < order {
			t.Errorf("%q is out of order:\n%s", want, script)
		}
		order = i
	}
	if strings.Contains(script, "restart pmon") || strings.Contains(script, "MINSTART") || strings.Contains(script, "MAXPWM") {
		t.Errorf("script touches more than the mode's lines:\n%s", script)
	}
	if !strings.Contains(r.log.String(), "sonic fan mode quiet: fancontrol-F2B FCTEMPS "+fanChipFile+" MINTEMP 61 MAXTEMP 68 THYST 1 MINSTOP 64 MINPWM 64 on every PWM") {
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
	if !strings.Contains(r.fr.FanScripts[1], `vals = {"FCTEMPS":"`+fanIntakeFile+`","MAXTEMP":"45","MINPWM":"89","MINSTOP":"89","MINTEMP":"26","THYST":"3"}`) {
		t.Errorf("Default script: %s", r.fr.FanScripts[1])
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
		want := []string{`"MINPWM":"77","MINSTOP":"77","MINTEMP":"61"`, `"MAXTEMP":"66","MINPWM":"77","MINSTOP":"77","MINTEMP":"58"`}[i]
		if !strings.Contains(r.fr.FanScripts[3+i], want) {
			t.Errorf("%+v script: %s", set, r.fr.FanScripts[3+i])
		}
		if sys := fanCollect(t, r); sys.FanMode != devicemodel.FanModeQuiet {
			t.Fatalf("%+v: after the write the switch reads %q", set, sys.FanMode)
		}
	}
}

// A file out of step with the other two -- pmon's running copy still on
// the intake sensor, or the boot file with another ramp -- reads as no
// mode, so the loop writes the configured one again.
func TestFanModeOutOfStepReadsAsNone(t *testing.T) {
	for name, re := range map[string][2]string{
		"pmon on the intake sensor":    {`("pmon": \{"FCTEMPS": "/sys/bus/i2c/devices/)7-004a`, "${1}5-0048"},
		"boot file full at 45":         {`("fancontrol-F2B": \{[^}]*"MAXTEMP": ")68`, "${1}45"},
		"fancontrol with hysteresis 3": {`("fancontrol": \{[^}]*"THYST": ")1`, "${1}3"},
	} {
		r := rig20261106(t, fixtureFanIntake)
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
