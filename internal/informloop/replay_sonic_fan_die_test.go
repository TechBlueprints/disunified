package informloop

import (
	"context"
	"log"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/TechBlueprints/disunified/internal/device"
	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/TechBlueprints/disunified/internal/drivers/sonic"
	"github.com/jamesbraid/unifi-emu/inform"
)

// The switch chip's temperature as Quiet's sixth input, through the loop,
// on the DX010's capture of 2026-11-27 (the five-sensor table at Clint's
// 20 % floor; the ASIC sensors poller on in the running config only; no
// helper) with 0017's fancontrol marker set, which no capture shows yet.
// fan_mode quiet writes once: the helper, the saved poller and the
// six-input table; the collects after it and a bridge restart write
// nothing. A helper that stopped and a reading gone stale are put back by
// the die's steps alone, fancontrol untouched. The operator's die limit is
// written once. And with 0017's marker gone the five-sensor table is
// written back once, without its MAXAGE line.
func TestReplaySonicFanDie(t *testing.T) {
	fr, err := sonic.NewFixtureRunner(filepath.Join("..", "..", "docs", "fixtures", "sonic-igmp-202511.20261116-6c8eb1cf7", "collect-fan-die.txt"))
	if err != nil {
		t.Fatal(err)
	}
	edit := func(re, with string) {
		t.Helper()
		rx := regexp.MustCompile(re)
		if !rx.MatchString(fr.Fixture) {
			t.Fatalf("the capture has no %s", re)
		}
		fr.Fixture = rx.ReplaceAllString(fr.Fixture, with)
	}
	edit(`"pmon_sensorage": "no"`, `"pmon_sensorage": "yes"`)
	var buf strings.Builder
	logger := log.New(&buf, "", 0)
	ctx := context.Background()
	options := map[string]string{"fan_floor_quiet": "20"}
	start := func() (*Loop, *device.Session) {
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
		l, err := New(desc, sess, Config{Logger: logger, Collector: coll, Controller: coll, CollectTimeout: 5 * time.Second, FanMode: devicemodel.FanModeQuiet})
		if err != nil {
			t.Fatal(err)
		}
		return l, sess
	}
	tables := func() int { return len(fr.FanScripts) }
	repairs := func() int { return len(fr.DieScripts) }
	last := func() string { return fr.FanScripts[len(fr.FanScripts)-1] }

	l, sess := start()
	l.collect(ctx)
	if tables() != 1 || repairs() != 0 || fr.DieSaves != 1 || !strings.Contains(buf.String(), "fan mode unknown -> quiet") {
		t.Fatalf("first write: %d tables, %d repairs, %d saves; log: %s", tables(), repairs(), fr.DieSaves, buf.String())
	}
	for _, w := range []string{"/usr/local/sbin/disunified-asic-temp", "sudo systemctl restart disunified-asic-temp", `"MAXAGE":"0+0+0+0+0+30","MAXTEMP":"50+50+70+70+70+100","MINPWM":"51","MINSTOP":"51","MINTEMP":"41+41+61+61+61+91"`} {
		if !strings.Contains(last(), w) {
			t.Errorf("the first write lacks %q: %s", w, last())
		}
	}
	l.collect(ctx)
	l.collect(ctx)
	if tables() != 1 || repairs() != 0 {
		t.Fatalf("a converged switch was written again: %d tables, %d repairs", tables(), repairs())
	}
	if fm := sysFanModeOf(t, sess); fm["mode"] != "quiet" {
		t.Errorf("sys_fan_mode %v after the six-input Quiet", fm)
	}

	// Bridge restart: nothing to write.
	l, _ = start()
	l.collect(ctx)
	if tables() != 1 || repairs() != 0 {
		t.Fatalf("a restarted bridge wrote: %d tables, %d repairs", tables(), repairs())
	}

	// The helper stopped, then its reading stale: the die's steps alone,
	// one each.
	edit(`"service":"active"`, `"service":"inactive"`)
	l.collect(ctx)
	l.collect(ctx)
	edit(`"file":\["1795799397","85000"\]`, `"file":["1795799360","85000"]`)
	l.collect(ctx)
	l.collect(ctx)
	if tables() != 1 || repairs() != 2 || fr.DieSaves != 1 {
		t.Fatalf("repairs: %d tables, %d repairs, %d saves; log: %s", tables(), repairs(), fr.DieSaves, buf.String())
	}
	for _, s := range fr.DieScripts {
		if !strings.Contains(s, "sudo systemctl restart disunified-asic-temp") || strings.Contains(s, "fancontrol") {
			t.Errorf("a repair: %s", s)
		}
	}

	// The operator's die limit.
	options = map[string]string{"fan_floor_quiet": "20", "fan_die_full": "101"}
	l, _ = start()
	l.collect(ctx)
	l.collect(ctx)
	if tables() != 2 || !strings.Contains(last(), `"MAXTEMP":"50+50+70+70+70+101","MINPWM":"51","MINSTOP":"51","MINTEMP":"41+41+61+61+61+92"`) {
		t.Fatalf("the die at 101: %d tables; %s", tables(), last())
	}

	// 0017's marker gone: the five-sensor table, once, its MAXAGE dropped.
	edit(`"pmon_sensorage": "yes"`, `"pmon_sensorage": "no"`)
	l, sess = start()
	l.collect(ctx)
	l.collect(ctx)
	if tables() != 3 || !strings.Contains(last(), `"MAXAGE":"","MAXTEMP":"50+50+70+70+70","MINPWM":"51"`) {
		t.Fatalf("the fallback: %d tables; %s", tables(), last())
	}
	if fm := sysFanModeOf(t, sess); fm["mode"] != "quiet" {
		t.Errorf("sys_fan_mode %v after the fallback", fm)
	}
}
