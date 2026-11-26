package informloop

import (
	"context"
	"log"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/TechBlueprints/disunified/internal/device"
	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/TechBlueprints/disunified/internal/drivers/sonic"
	"github.com/jamesbraid/unifi-emu/inform"
)

// The DX010's fan mode through the loop, on its capture of 2026-11-26 (all
// three files on the chip-only Quiet table of 11-25, 61-68 °C at a 20 %
// floor; the five board sensors' limits read; pmon's fancontrol without
// kit patch 0016): fan_mode quiet reads no mode, writes the chip table full
// at the sensor's 70 °C limit once, and the collects after it write
// nothing; a bridge restart (a new collector and loop on the same switch)
// reads the mode back and writes nothing; fan_mode default puts the stock
// table back, and quiet the chip table again. Then the operator sets a ramp
// of his own: the switch no longer matches, is written once and reads
// Quiet after. Last, the capture taken after 0016's fancontrol was
// installed and the five-sensor table written: read back with Clint's
// floor, and written once on the driver's own. The inform carries sys_fan_mode in the
// gateway's shape throughout.
func TestReplaySonicFanMode(t *testing.T) {
	fr, err := sonic.NewFixtureRunner(filepath.Join("..", "..", "docs", "fixtures", "sonic-igmp-202511.20261116-6c8eb1cf7", "collect-fan-limits.txt"))
	if err != nil {
		t.Fatal(err)
	}
	var buf strings.Builder
	logger := log.New(&buf, "", 0)
	ctx := context.Background()
	options := map[string]string{}
	start := func(want devicemodel.FanMode) (*Loop, *device.Session) {
		t.Helper()
		coll := sonic.NewCollector(fr)
		coll.Log = logger
		if err := coll.SetFanOptions(options); err != nil {
			t.Fatal(err)
		}
		snap, err := coll.Start(ctx)
		if err != nil {
			t.Fatal(err)
		}
		desc := inform.Descriptor{MAC: snap.System.MAC, Model: "USWF07D"}
		sess := device.NewSession(desc, "http://192.0.2.1:8080/inform", device.State{Adopted: true, Key: "0123456789abcdef0123456789abcdef"}, nil, time.Now())
		l, err := New(desc, sess, Config{Logger: logger, Collector: coll, Controller: coll, CollectTimeout: 5 * time.Second, FanMode: want})
		if err != nil {
			t.Fatal(err)
		}
		return l, sess
	}
	writes := func() int { return strings.Count(strings.Join(fr.Recorded(), "\n"), "disunified-fancontrol") }
	last := func() string { return fr.FanScripts[len(fr.FanScripts)-1] }

	// The switch as it was: Quiet's 11-25 table is no mode now.
	l, sess := start(devicemodel.FanModeQuiet)
	l.collect(ctx)
	if writes() != 1 || !strings.Contains(buf.String(), "fan mode unknown -> quiet") {
		t.Fatalf("writes %d; log: %s", writes(), buf.String())
	}
	if fm := sysFanModeOf(t, sess); fm["caps"] != float64(3) || fm["mode"] != nil {
		t.Errorf("the writing cycle reports what it read: %v", fm)
	}
	if !strings.Contains(last(), `"FCTEMPS":"/sys/bus/i2c/devices/7-004a/hwmon/hwmon*/temp1_input","MAXTEMP":"70","MINPWM":"64","MINSTOP":"64","MINTEMP":"61","THYST":"1"`) {
		t.Errorf("the Quiet write: %s", last())
	}
	l.collect(ctx)
	l.collect(ctx)
	if writes() != 1 {
		t.Fatalf("a converged switch was written again (%d writes)", writes())
	}
	if fm := sysFanModeOf(t, sess); fm["mode"] != "quiet" {
		t.Errorf("sys_fan_mode %v after Quiet", fm)
	}

	// Bridge restart, same setting: nothing to write.
	l, _ = start(devicemodel.FanModeQuiet)
	l.collect(ctx)
	if writes() != 1 {
		t.Fatalf("a restarted bridge rewrote a converged switch (%d writes)", writes())
	}

	// Default: the stock table on the intake sensor.
	l, sess = start(devicemodel.FanModeDefault)
	l.collect(ctx)
	l.collect(ctx)
	if writes() != 2 || !strings.Contains(buf.String(), "fan mode quiet -> default") {
		t.Fatalf("Default: %d writes, want 2 in all; log: %s", writes(), buf.String())
	}
	if !strings.Contains(last(), `"FCTEMPS":"/sys/bus/i2c/devices/5-0048/hwmon/hwmon*/temp1_input","MAXTEMP":"45","MINPWM":"89","MINSTOP":"89","MINTEMP":"26","THYST":"3"`) {
		t.Errorf("the Default write: %s", last())
	}
	if fm := sysFanModeOf(t, sess); fm["mode"] != "default" {
		t.Errorf("sys_fan_mode %v after Default", fm)
	}

	// Back to Quiet, Clint's standing choice.
	l, sess = start(devicemodel.FanModeQuiet)
	l.collect(ctx)
	l.collect(ctx)
	if writes() != 3 {
		t.Fatalf("Quiet: %d writes, want 3 in all", writes())
	}
	if fm := sysFanModeOf(t, sess); fm["mode"] != "quiet" {
		t.Errorf("sys_fan_mode %v after Quiet", fm)
	}

	// The operator's own floor and ramp for Quiet.
	options = map[string]string{"fan_floor_quiet": "30", "fan_ramp_quiet": "58-66"}
	l, sess = start(devicemodel.FanModeQuiet)
	l.collect(ctx)
	if fm := sysFanModeOf(t, sess); fm["caps"] != float64(3) || fm["mode"] != nil {
		t.Errorf("a switch on the driver's Quiet under the operator's reports %v, want no mode", fm)
	}
	l.collect(ctx)
	l.collect(ctx)
	if writes() != 4 || strings.Count(buf.String(), "fan mode unknown -> quiet") != 2 {
		t.Fatalf("the operator's Quiet: %d writes, want 4 in all; log: %s", writes(), buf.String())
	}
	if !strings.Contains(last(), `"MAXTEMP":"66","MINPWM":"77","MINSTOP":"77","MINTEMP":"58","THYST":"1"`) {
		t.Errorf("the last write: %s", last())
	}
	if fm := sysFanModeOf(t, sess); fm["mode"] != "quiet" {
		t.Errorf("sys_fan_mode %v after the operator's Quiet", fm)
	}

	// The switch after 0016's fancontrol went into pmon and a bridge wrote
	// the five-sensor table at Clint's 20 % floor (its capture of 12:31 MST
	// the same day): with that floor a restarted bridge reads Quiet and
	// writes nothing; on the driver's own 25 % it writes the table once.
	fr, err = sonic.NewFixtureRunner(filepath.Join("..", "..", "docs", "fixtures", "sonic-igmp-202511.20261116-6c8eb1cf7", "collect-fan-multi.txt"))
	if err != nil {
		t.Fatal(err)
	}
	options = map[string]string{"fan_floor_quiet": "20"}
	l, sess = start(devicemodel.FanModeQuiet)
	l.collect(ctx)
	l.collect(ctx)
	if writes() != 0 {
		t.Fatalf("a restart on the live five-sensor table wrote %d times", writes())
	}
	if fm := sysFanModeOf(t, sess); fm["mode"] != "quiet" {
		t.Errorf("sys_fan_mode %v on the five-sensor table", fm)
	}
	options = map[string]string{}
	l, sess = start(devicemodel.FanModeQuiet)
	l.collect(ctx)
	l.collect(ctx)
	l.collect(ctx)
	if writes() != 1 {
		t.Fatalf("the five-sensor Quiet at 25 %%: %d writes, want 1", writes())
	}
	if !strings.Contains(last(), `"MAXTEMP":"50+50+70+70+70","MINPWM":"64","MINSTOP":"64","MINTEMP":"41+41+61+61+61","THYST":"1+1+1+1+1"`) || !strings.Contains(last(), "MULTISENSOR=1") {
		t.Errorf("the five-sensor write: %s", last())
	}
	if fm := sysFanModeOf(t, sess); fm["mode"] != "quiet" {
		t.Errorf("sys_fan_mode %v after the five-sensor Quiet", fm)
	}
}
