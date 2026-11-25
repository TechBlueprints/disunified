package sonic

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The DX010 on the kit's image, captured 2026-11-07 with the fancontrol
// section: F2B airflow, all three files at patch 0012's 20 % floor, which
// was Quiet until 2026-11-25 and is options.fan_floor_quiet: 20 since.
const fixtureFan = "../../../docs/fixtures/sonic-igmp-202511.20261106-f2e25f54c/collect-fan.txt"

var both = []devicemodel.FanMode{devicemodel.FanModeDefault, devicemodel.FanModeQuiet}

func fanCollect(t *testing.T, r *controlRig) devicemodel.System {
	t.Helper()
	snap, err := r.c.Collect(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return snap.System
}

// quiet20 is the operator's setting the capture was taken under.
var quiet20 = map[devicemodel.FanMode]int{devicemodel.FanModeQuiet: 20}

// The capture reads as Quiet where the operator's Quiet floor is 20 %, with
// both modes offered. Under the driver's own floors (Quiet 25 %) a switch
// booted from the kit's image reads as no mode, so the loop writes Quiet.
func TestFanModeReadBack(t *testing.T) {
	r := rig20261106(t, fixtureFan)
	r.c.FanFloors = quiet20
	sys := fanCollect(t, r)
	if !slices.Equal(sys.FanModes, both) || sys.FanMode != devicemodel.FanModeQuiet {
		t.Fatalf("FanModes %v FanMode %q, want %v quiet", sys.FanModes, sys.FanMode, both)
	}
	if strings.Contains(r.log.String(), "fan mode not offered") {
		t.Errorf("log: %s", r.log)
	}
	r = rig20261106(t, fixtureFan)
	if sys := fanCollect(t, r); !slices.Equal(sys.FanModes, both) || sys.FanMode != "" {
		t.Fatalf("driver floors: FanModes %v FanMode %q, want %v and no mode", sys.FanModes, sys.FanMode, both)
	}
}

// The floors: Default 35 %, Quiet 25 %, each the operator's to set from 20
// to 100 %; a percentage is fancontrol's 0-255 value rounded to the nearest.
func TestFanFloors(t *testing.T) {
	for pct, pwm := range map[int]string{20: "51", 25: "64", 30: "77", 35: "89", 100: "255"} {
		if got := fanPWM(pct); got != pwm {
			t.Errorf("%d %% = PWM %s, want %s", pct, got, pwm)
		}
	}
	fs := parseFan(sections(rig20261106(t, fixtureFan).fr.Fixture)["fancontrol"])
	got := fs.floors(nil)
	if got[devicemodel.FanModeDefault] != (fanFloor{"26", "89", "89"}) || got[devicemodel.FanModeQuiet] != (fanFloor{"35", "64", "64"}) {
		t.Errorf("driver floors %v", got)
	}
	got = fs.floors(map[devicemodel.FanMode]int{devicemodel.FanModeDefault: 40, devicemodel.FanModeQuiet: 30})
	if got[devicemodel.FanModeDefault] != (fanFloor{"26", "102", "102"}) || got[devicemodel.FanModeQuiet] != (fanFloor{"35", "77", "77"}) {
		t.Errorf("operator's floors %v", got)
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
}

// Default writes the stock floor to the direction file, copies it over
// fancontrol and into pmon and restarts only fancontrol; the next collect
// reads Default from all three. Quiet then writes its 25 % floor, and the
// operator's own Quiet floor when one is set. None touches MINSTART,
// MAXTEMP or MAXPWM.
func TestFanModeApply(t *testing.T) {
	r := rig20261106(t, fixtureFan)
	fanCollect(t, r)
	ctx := context.Background()
	if err := r.c.ApplyFanMode(ctx, devicemodel.FanModeDefault); err != nil {
		t.Fatal(err)
	}
	if got := r.fr.Recorded(); len(got) != 1 || got[0] != fanCommand {
		t.Fatalf("commands %q, want one %q", got, fanCommand)
	}
	script := r.fr.FanScripts[0]
	for _, want := range []string{
		`d=/usr/share/sonic/device/x86_64-cel_seastone-r0`,
		`src="$d/fancontrol-F2B"`,
		`vals = {"MINPWM":"89","MINSTOP":"89","MINTEMP":"26"}`,
		`sudo cp "$src" "$d/fancontrol"`,
		`docker cp "$d/fancontrol" pmon:/etc/fancontrol`,
		`docker exec pmon supervisorctl restart fancontrol`,
	} {
		if !strings.Contains(script, want) {
			t.Errorf("script lacks %q:\n%s", want, script)
		}
	}
	if strings.Contains(script, "restart pmon") || strings.Contains(script, "MINSTART") || strings.Contains(script, "MAXPWM") {
		t.Errorf("script touches more than the floor:\n%s", script)
	}
	sys := fanCollect(t, r)
	if sys.FanMode != devicemodel.FanModeDefault {
		t.Fatalf("after Default the switch reads %q", sys.FanMode)
	}
	sec := sections(r.fr.Fixture)["fancontrol"]
	if !strings.Contains(sec, `"MINSTART": "89"`) || !strings.Contains(sec, `"MAXPWM": "255"`) {
		t.Errorf("the rest of the table changed: %s", sec)
	}
	if err := r.c.ApplyFanMode(ctx, devicemodel.FanModeQuiet); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.fr.FanScripts[1], `vals = {"MINPWM":"64","MINSTOP":"64","MINTEMP":"35"}`) {
		t.Errorf("Quiet script: %s", r.fr.FanScripts[1])
	}
	if sys := fanCollect(t, r); sys.FanMode != devicemodel.FanModeQuiet {
		t.Fatalf("after Quiet the switch reads %q", sys.FanMode)
	}
	// The operator moves Quiet's floor: the switch no longer matches, and
	// the write carries the new one.
	r.c.FanFloors = map[devicemodel.FanMode]int{devicemodel.FanModeQuiet: 30}
	if sys := fanCollect(t, r); sys.FanMode != "" {
		t.Fatalf("a 25 %% switch under fan_floor_quiet 30 reads %q", sys.FanMode)
	}
	if err := r.c.ApplyFanMode(ctx, devicemodel.FanModeQuiet); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.fr.FanScripts[2], `vals = {"MINPWM":"77","MINSTOP":"77","MINTEMP":"35"}`) {
		t.Errorf("Quiet at 30 %% script: %s", r.fr.FanScripts[2])
	}
	if sys := fanCollect(t, r); sys.FanMode != devicemodel.FanModeQuiet {
		t.Fatalf("after Quiet at 30 %% the switch reads %q", sys.FanMode)
	}
}

// A file out of step with the other two (here one at 25 % under a 20 %
// Quiet floor) -- pmon's running copy, or the boot file -- reads as no mode, so the
// loop writes the configured one again.
func TestFanModeOutOfStepReadsAsNone(t *testing.T) {
	for name, re := range map[string]*regexp.Regexp{
		"pmon at 25 %":      regexp.MustCompile(`("pmon": \{[^}]*"MINPWM": ")51`),
		"boot file at 25 %": regexp.MustCompile(`("fancontrol-F2B": \{[^}]*"MINPWM": ")51`),
	} {
		r := rig20261106(t, fixtureFan)
		r.c.FanFloors = quiet20
		if !re.MatchString(r.fr.Fixture) {
			t.Fatalf("%s: the capture no longer has the line", name)
		}
		r.fr.Fixture = re.ReplaceAllString(r.fr.Fixture, "${1}64")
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
