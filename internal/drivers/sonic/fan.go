package sonic

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// Fan mode (docs/drivers/sonic.md §11.15): the fancontrol table of a
// platform whose ten chassis fans are driven by lm-sensors' fancontrol in
// pmon. A mode names the sensors every PWM follows, the ramp over each and
// the floor. The Celestica DX010 (x86_64-cel_seastone-r0) is the one
// platform with measured tables:
//
//   - Default is the platform's own table (2017, pwmconfig): the intake
//     sensor, the ramp from 26 °C to full at 45 °C, never below 35 %
//     (PWM 89), hysteresis 3 °C.
//   - Quiet follows all five board sensors (since 2026-11-26), on an image
//     whose fancontrol takes several sensors per PWM (the image kit's
//     sonic-buildimage 0016, marked MULTISENSOR=1): each sensor reaches
//     full speed exactly at its high limit, the kernel's temp1_max as read
//     each collect, which is where the platform's thermal policy stops
//     fancontrol for full speed (Clint, 2026-11-26: at that number the fans
//     are at 100 %). The chip sensor's ramp starts at 61 °C, where the fans
//     hold it; every other sensor's ramp has the same span under its own
//     limit. By default, at the platform's limits: the two front-panel
//     sensors 41-50, the sensor beside the switch chip and the two
//     rear-panel sensors 61-70. 25 % (PWM 64) below every ramp, hysteresis
//     1 °C. fancontrol writes the highest duty any sensor asks for. With
//     the chip's monitors in STATE_DB and kit patch 0017 (SENSORAGE=1),
//     the switch chip's own temperature is a sixth input, full at
//     options.fan_die_full (fan_die.go).
//   - On an image without 0016, Quiet is the chip sensor alone, full at its
//     read limit (61-70 by default), logged once.
//
// Quiet's history: until 2026-11-25 it followed the intake (floor to
// 35 °C), and with the rack at an intake of 33 °C the fans sat on the
// floor while the chip sensor read 68 °C; from 2026-11-25 to 11-26 it
// followed the chip sensor alone, 61-68, full two degrees under its 70 °C
// limit so that the policy stayed a backstop. The chip sensor is the
// platform's "ASIC temp sensor", an lm75 on the board, not the die (whose
// own monitors read about 25 °C above it). The ramp is steep, so its start
// is in effect the temperature the fans hold; 61 is the lowest start that
// leaves them on the floor in a cool room, not a figure from the chip's
// specification (none was read).
//
// Each mode's floor is the operator's to set, in percent of full duty
// (options.fan_floor_default, options.fan_floor_quiet), from fanFloorMin
// to 100. Never lower: 15 % ran the ASIC past 62 °C on the bench without
// levelling, and 20 % is what 0012's images boot at. So is each mode's
// ramp (options.fan_ramp_default, fan_ramp_quiet: "<start>-<full>" in °C;
// Quiet's names the chip sensor's, and the other sensors take its span),
// within the table's limits: full speed by the sensor's high limit, and a
// ramp of fanRampSpanMin degrees or more.
//
// How this fancontrol ramps (pmon's /usr/sbin/fancontrol, read and run
// against temperature sweeps 2026-11-25 and 11-26): warming, a sensor's
// duty stays on the floor up to MINTEMP and then follows the line to
// MAXPWM at MAXTEMP; cooling, it follows the same line THYST degrees
// behind (full until MAXTEMP-THYST, the floor at MINTEMP-THYST). MINSTOP
// is read and not used. A sensor that cannot be read ends fancontrol with
// the fans at full.
//
// When a read limit is not the platform's own (issue #6: the platform's
// sensors.conf gave both 0x48 sensors the front-panel sensor's 50 °C until
// kit patch 0015), it is logged once and the read limit is used: the
// policy acts on that one. A limit that cannot be read, or that leaves no
// ramp, refuses Quiet with the reason.
//
// MINSTART and MAXPWM are the same in both, and thermalctld's policies
// (fancontrol stopped, so full speed, over any high threshold) stay as
// they are. Only the F2B table was measured; a B2F unit is offered nothing.
//
// The boot script (/etc/init.d/fancontrol.sh) copies fancontrol-<airflow>
// over fancontrol and pmon copies that into its /etc/fancontrol at every
// start, so a mode is written to fancontrol-<airflow>, copied over
// fancontrol and into pmon, and only fancontrol is restarted inside pmon.
// The mode reported is read back from all three each collect; any of them
// out of step reads as no mode, and the loop writes the configured one.

// fanFloorMin is the lowest floor an operator may set, in percent.
const fanFloorMin = 20

// fanRampSpanMin is the narrowest ramp an operator may set, in °C from the
// floor to full duty: a steeper one is a higher gain around a chip that
// takes minutes to answer.
const fanRampSpanMin = 5

// fanSensor is a board sensor a table can follow: an lm75's i2c device and
// the platform's own high limit for it in °C (sonic_platform/thermal.py).
type fanSensor struct {
	Dev   string
	Limit int
}

// fanTable is a mode's table on a platform: the sensor it follows (the
// i2c device of an lm75), the ramp over it in °C, the hysteresis, and the
// floor in percent of full duty. StartMin and FullMax bound an operator's
// ramp: FullMax is the sensor's high limit in the platform's table.
//
// A table with All follows every sensor it lists on a fancontrol that takes
// several (MULTISENSOR=1), Sensor among them, and Sensor alone on one that
// does not. Its Full is the sensor's read high limit (zero here), and each
// other sensor's ramp has Sensor's span and ends at its own read limit.
type fanTable struct {
	Sensor            string
	Start, Full, Hyst int
	Pct               int
	StartMin, FullMax int
	All               []fanSensor
	// Die says the switch chip's own monitors are an input too, where the
	// switch has them and pmon's fancontrol takes a sensor with an age
	// (fan_die.go), with DieHyst as its hysteresis.
	Die     bool
	DieHyst int
}

// fanPlatforms are the platforms with measured tables, by airflow.
var fanPlatforms = map[string]map[string]map[devicemodel.FanMode]fanTable{
	"x86_64-cel_seastone-r0": {
		"F2B": {
			// The intake (front-panel sensor 1; high limit 50).
			devicemodel.FanModeDefault: {Sensor: "5-0048", Start: 26, Full: 45, Hyst: 3, Pct: 35, StartMin: 20, FullMax: 48},
			// Every board sensor, the one beside the switch chip leading. A
			// start under what the floor reaches only runs the fans above the
			// floor in every room.
			devicemodel.FanModeQuiet: {Sensor: "7-004a", Start: 61, Hyst: 1, Pct: 25, StartMin: 40, FullMax: 70, Die: true, DieHyst: 2, All: []fanSensor{
				{"5-0048", 50},  // front-panel sensor 1, the intake
				{"6-0049", 50},  // front-panel sensor 2
				{"7-004a", 70},  // beside the switch chip
				{"14-0048", 70}, // rear-panel sensor 1
				{"15-004e", 70}, // rear-panel sensor 2
			}},
		},
	},
}

// fanSet is what an operator set for a mode; a zero field is the table's.
// Die is the switch chip's temperature at full speed (Quiet only).
type fanSet struct{ Pct, Start, Full, Die int }

// fanKeys are the fancontrol lines a mode sets on every PWM, in the order
// they are logged.
// MAXAGE is set only by a table with the die (fan_die.go): a table without
// it has no MAXAGE line.
var fanKeys = []string{"FCTEMPS", "MINTEMP", "MAXTEMP", "THYST", "MAXAGE", "MINSTOP", "MINPWM"}

// fanFloor is what a mode sets on every PWM: fanKeys' values. A table that
// follows several sensors joins each line's per-sensor values with "+", in
// the same order on every line.
type fanFloor map[string]string

func (fl fanFloor) String() string {
	var b strings.Builder
	for _, k := range fanKeys {
		if fl[k] == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteString(" ")
		}
		b.WriteString(k + " " + fl[k])
	}
	return b.String()
}

// files are the sensor files the table names.
func (fl fanFloor) files() []string { return strings.Split(fl["FCTEMPS"], "+") }

// fanSensorFile is the temperature file of an lm75 by its i2c device, as
// the platform's own tables name it (hwmon numbers move across boots).
func fanSensorFile(dev string) string {
	return "/sys/bus/i2c/devices/" + dev + "/hwmon/hwmon*/temp1_input"
}

// fanPWM is a duty in percent as fancontrol's 0-255 value, rounded to the
// nearest (20 % = 51, 25 % = 64, 30 % = 77, 35 % = 89).
func fanPWM(pct int) string { return strconv.Itoa((pct*255 + 50) / 100) }

// fanFloorOption reads options.fan_floor_<mode>: a percentage from
// fanFloorMin to 100, with or without the sign; 0 for unset.
func fanFloorOption(name, v string) (int, error) {
	v = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "%"))
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < fanFloorMin || n > 100 {
		return 0, fmt.Errorf("sonic: %s must be a percentage from %d to 100, got %q", name, fanFloorMin, v)
	}
	return n, nil
}

// fanRampOption reads options.fan_ramp_<mode>: "<start>-<full>" in whole
// °C at the mode's sensor (Quiet's: the chip sensor), zeros for unset. It
// must fit every platform's table for the mode (there is one), so a ramp
// that would reach full speed only past the sensor's limit in the
// platform's table is refused at start; one past the limit the switch
// reads is refused at the collect (fanState.plan).
func fanRampOption(name string, mode devicemodel.FanMode, v string) (start, full int, err error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, 0, nil
	}
	a, b, ok := strings.Cut(v, "-")
	start, e1 := strconv.Atoi(strings.TrimSpace(a))
	full, e2 := strconv.Atoi(strings.TrimSpace(b))
	if !ok || e1 != nil || e2 != nil {
		return 0, 0, fmt.Errorf("sonic: %s must be <start>-<full> in whole degrees C, got %q", name, v)
	}
	for _, airflows := range fanPlatforms {
		for _, tables := range airflows {
			t, ok := tables[mode]
			if !ok {
				continue
			}
			if start < t.StartMin || full > t.FullMax || full-start < fanRampSpanMin {
				return 0, 0, fmt.Errorf("sonic: %s must start at %d C or above, reach full speed by %d C and span %d C or more, got %q", name, t.StartMin, t.FullMax, fanRampSpanMin, v)
			}
		}
	}
	return start, full, nil
}

// SetFanOptions reads the fan options of a device's config
// (fan_floor_<mode>, fan_ramp_<mode>, fan_die_full) into FanSet.
func (c *Collector) SetFanOptions(options map[string]string) error {
	c.FanSet = nil
	for m, name := range map[devicemodel.FanMode]string{devicemodel.FanModeDefault: "default", devicemodel.FanModeQuiet: "quiet"} {
		pct, err := fanFloorOption("fan_floor_"+name, options["fan_floor_"+name])
		if err != nil {
			return err
		}
		start, full, err := fanRampOption("fan_ramp_"+name, m, options["fan_ramp_"+name])
		if err != nil {
			return err
		}
		if pct != 0 || start != 0 {
			if c.FanSet == nil {
				c.FanSet = map[devicemodel.FanMode]fanSet{}
			}
			c.FanSet[m] = fanSet{Pct: pct, Start: start, Full: full}
		}
	}
	die, err := fanDieOption(options["fan_die_full"])
	if err != nil {
		return err
	}
	if die != 0 {
		if c.FanSet == nil {
			c.FanSet = map[devicemodel.FanMode]fanSet{}
		}
		o := c.FanSet[devicemodel.FanModeQuiet]
		o.Die = die
		c.FanSet[devicemodel.FanModeQuiet] = o
	}
	return nil
}

// fanState is the collector's fancontrol section.
type fanState struct {
	Platform string
	Airflow  string
	Files    map[string]map[string]string // "fancontrol", "fancontrol-F2B", "pmon" -> key -> distinct values
	// Multi is whether pmon's /usr/sbin/fancontrol follows several sensors
	// per PWM (MULTISENSOR=1): "yes", "no", "" when pmon was not asked (a
	// capture from before 2026-11-26, docker not reachable).
	Multi string
	// Max is each i2c sensor's temp1_max in millidegrees, by device; nil
	// in a capture from before 2026-11-26.
	Max map[string]string
	// SensorAge is whether pmon's fancontrol takes a sensor with an age
	// (SENSORAGE=1, kit patch 0017), as Multi.
	SensorAge string
	// Monitors is the number of temperature_N fields in STATE_DB
	// ASIC_TEMPERATURE_INFO; -1 in a capture from before 2026-11-27.
	Monitors int
	// Poller and Helper are the die input's poller rows and helper
	// (fan_die.go); nil in a capture from before 2026-11-27.
	Poller *diePoller
	Helper *dieHelper
}

// parseFan reads the fancontrol section; nil when the platform has no
// fancontrol (the VS, a capture from before the section).
func parseFan(body string) *fanState {
	var raw map[string]json.RawMessage
	if strings.TrimSpace(body) == "" || json.Unmarshal([]byte(body), &raw) != nil || len(raw) == 0 {
		return nil
	}
	fs := &fanState{Files: map[string]map[string]string{}, Monitors: -1}
	for k, v := range raw {
		switch k {
		case "platform":
			_ = json.Unmarshal(v, &fs.Platform)
		case "airflow":
			_ = json.Unmarshal(v, &fs.Airflow)
		case "pmon_multisensor":
			_ = json.Unmarshal(v, &fs.Multi)
		case "temp_max":
			_ = json.Unmarshal(v, &fs.Max)
		case "pmon_sensorage":
			_ = json.Unmarshal(v, &fs.SensorAge)
		case "asic_monitors":
			_ = json.Unmarshal(v, &fs.Monitors)
		case "asic_poller":
			fs.Poller = &diePoller{}
			_ = json.Unmarshal(v, fs.Poller)
		case "asic_helper":
			fs.Helper = &dieHelper{}
			_ = json.Unmarshal(v, fs.Helper)
		default:
			var m map[string]string
			if json.Unmarshal(v, &m) == nil {
				fs.Files[k] = m
			}
		}
	}
	if fs.Platform == "" {
		return nil
	}
	return fs
}

// limit is a sensor's high limit as the switch reads it, in whole °C
// (rounded down, so full speed is never past it).
func (fs *fanState) limit(dev string) (int, error) {
	v, ok := fs.Max[dev]
	if !ok {
		return 0, fmt.Errorf("the high limit (temp1_max) of %s could not be read", dev)
	}
	n, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("the high limit (temp1_max) of %s reads %q", dev, v)
	}
	return n / 1000, nil
}

// fanPlan is what a collect's section allows: each mode's lines, the
// reason a mode of the platform's is refused, and notes to log once (by
// key).
type fanPlan struct {
	floors  map[devicemodel.FanMode]fanFloor
	refused map[devicemodel.FanMode]string
	notes   map[string]string
}

// plan builds the modes this switch can be set to (the platform's tables,
// with the operator's floor and ramp from set); no floors when none: an
// unmeasured platform or airflow, or the direction file missing.
func (fs *fanState) plan(set map[devicemodel.FanMode]fanSet) fanPlan {
	p := fanPlan{refused: map[devicemodel.FanMode]string{}, notes: map[string]string{}}
	if fs == nil || fs.Files["fancontrol-"+fs.Airflow] == nil {
		return p
	}
	tables := fanPlatforms[fs.Platform][fs.Airflow]
	if tables == nil {
		return p
	}
	p.floors = map[devicemodel.FanMode]fanFloor{}
	for m, t := range tables {
		o := set[m]
		if o.Pct != 0 {
			t.Pct = o.Pct
		}
		if o.Start != 0 || o.Full != 0 {
			t.Start, t.Full = o.Start, o.Full
		}
		fl := fanFloor{"MINSTOP": fanPWM(t.Pct), "MINPWM": fanPWM(t.Pct)}
		if t.All == nil {
			fl["FCTEMPS"] = fanSensorFile(t.Sensor)
			fl["MINTEMP"] = strconv.Itoa(t.Start)
			fl["MAXTEMP"] = strconv.Itoa(t.Full)
			fl["THYST"] = strconv.Itoa(t.Hyst)
			p.floors[m] = fl
			continue
		}
		if why := fs.sensorLines(t, o, fl, p.notes); why != "" {
			p.refused[m] = why
			continue
		}
		p.floors[m] = fl
	}
	return p
}

// sensorLines fills the sensor lines of a table with All: every sensor
// when pmon's fancontrol takes several, the leading one alone otherwise.
// It answers why no table can be made ("" when one was). o is what the
// operator set: the leading sensor's full speed, the die's.
func (fs *fanState) sensorLines(t fanTable, o fanSet, fl fanFloor, notes map[string]string) string {
	own := o.Full != 0
	note := func(s fanSensor, lim int) {
		if lim != s.Limit {
			notes["fan-limit "+s.Dev+" "+strconv.Itoa(lim)] = fmt.Sprintf("fan sensor %s's high limit reads %d C, the platform's table says %d C; Quiet goes to full speed at the %d C the policy acts on (a 0x48 sensor on a 50 C limit is the platform sensors.conf collision of issue #6, fixed by kit patch 0015)", s.Dev, lim, s.Limit, lim)
		}
	}
	var lead fanSensor
	for _, s := range t.All {
		if s.Dev == t.Sensor {
			lead = s
		}
	}
	lim, err := fs.limit(lead.Dev)
	if err != nil {
		return err.Error()
	}
	note(lead, lim)
	if !own {
		t.Full = lim
	}
	if t.Full > lim {
		return fmt.Sprintf("fan_ramp_quiet reaches full speed at %d C, past %s's high limit of %d C", t.Full, lead.Dev, lim)
	}
	span := t.Full - t.Start
	if span < fanRampSpanMin {
		return fmt.Sprintf("%s's high limit of %d C leaves a ramp from %d C of %d C, under %d C", lead.Dev, lim, t.Start, span, fanRampSpanMin)
	}
	if fs.Multi != "yes" {
		notes["fan-single"] = fmt.Sprintf("pmon's fancontrol follows one sensor per PWM (no MULTISENSOR=1: an image without kit patch 0016), so Quiet follows %s alone, %d-%d C", lead.Dev, t.Start, t.Full)
		fl["FCTEMPS"] = fanSensorFile(lead.Dev)
		fl["MINTEMP"] = strconv.Itoa(t.Start)
		fl["MAXTEMP"] = strconv.Itoa(t.Full)
		fl["THYST"] = strconv.Itoa(t.Hyst)
		return ""
	}
	var files, mins, maxs, hysts, ages []string
	for _, s := range t.All {
		start, full := t.Start, t.Full
		if s.Dev != lead.Dev {
			l, err := fs.limit(s.Dev)
			if err != nil {
				return err.Error()
			}
			note(s, l)
			if l-span <= 0 {
				return fmt.Sprintf("%s's high limit of %d C leaves no room for a %d C ramp", s.Dev, l, span)
			}
			start, full = l-span, l
		}
		files = append(files, fanSensorFile(s.Dev))
		mins = append(mins, strconv.Itoa(start))
		maxs = append(maxs, strconv.Itoa(full))
		hysts = append(hysts, strconv.Itoa(t.Hyst))
		ages = append(ages, "0")
	}
	// The die (fan_die.go): full at its limit, the chip sensor's span under
	// it, read with an age.
	if t.Die {
		if why := fs.dieWhy(); why != "" {
			notes["fan-die "+why] = "Quiet follows the board sensors without the switch chip's own temperature: " + why
		} else {
			full := o.Die
			if full == 0 {
				full = fanDieFullDefault
			}
			files = append(files, fanDieFile)
			mins = append(mins, strconv.Itoa(full-span))
			maxs = append(maxs, strconv.Itoa(full))
			hysts = append(hysts, strconv.Itoa(t.DieHyst))
			ages = append(ages, strconv.Itoa(fanDieMaxAge))
			fl["MAXAGE"] = strings.Join(ages, "+")
		}
	}
	fl["FCTEMPS"] = strings.Join(files, "+")
	fl["MINTEMP"] = strings.Join(mins, "+")
	fl["MAXTEMP"] = strings.Join(maxs, "+")
	fl["THYST"] = strings.Join(hysts, "+")
	return ""
}

// floors are the modes this switch can be set to with each one's lines;
// nil when none.
func (fs *fanState) floors(set map[devicemodel.FanMode]fanSet) map[devicemodel.FanMode]fanFloor {
	p := fs.plan(set)
	if len(p.floors) == 0 {
		return nil
	}
	return p.floors
}

// why says what plan() found missing, for the refusal.
func (fs *fanState) why() string {
	switch {
	case fs == nil:
		return "the platform has no fancontrol table"
	case fanPlatforms[fs.Platform] == nil:
		return fmt.Sprintf("no measured fan floors for platform %s", fs.Platform)
	case fs.Airflow == "":
		return "the boot script recorded no fan airflow (fan_airflow)"
	case fanPlatforms[fs.Platform][fs.Airflow] == nil:
		return fmt.Sprintf("no measured fan floors for %s airflow on %s", fs.Airflow, fs.Platform)
	case fs.Files["fancontrol-"+fs.Airflow] == nil:
		return "fancontrol-" + fs.Airflow + " is missing"
	}
	return "no fan mode could be made"
}

// modeOf is the mode a file's lines match, "" for none. A file without one
// of the mode's lines (a table with no THYST), or with one the mode does
// not set (a MAXAGE beside a table without the die), matches nothing.
func modeOf(floors map[devicemodel.FanMode]fanFloor, f map[string]string) devicemodel.FanMode {
	for m, fl := range floors {
		match := true
		for _, k := range fanKeys {
			v, ok := f[k]
			if fl[k] == "" {
				if ok {
					match = false
				}
			} else if !ok || v != fl[k] {
				match = false
			}
		}
		if match {
			return m
		}
	}
	return ""
}

// mode is the mode the switch runs: the one fancontrol, its direction file
// and pmon's running copy all match. pmon's copy is skipped only when it
// could not be read (docker not reachable), which is logged.
func (fs *fanState) mode(floors map[devicemodel.FanMode]fanFloor) (devicemodel.FanMode, bool) {
	names := []string{"fancontrol", "fancontrol-" + fs.Airflow}
	pmon := fs.Files["pmon"] != nil
	if pmon {
		names = append(names, "pmon")
	}
	var cur devicemodel.FanMode
	for i, n := range names {
		m := modeOf(floors, fs.Files[n])
		if m == "" || (i > 0 && m != cur) {
			return "", pmon
		}
		cur = m
	}
	return cur, pmon
}

// fanReport fills the snapshot's fan-mode fields from the section.
func (c *Collector) fanReport(fs *fanState, sys *devicemodel.System) {
	p := fs.plan(c.FanSet)
	keys := make([]string, 0, len(p.notes))
	for k := range p.notes {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		c.warnOnce(k, "%s", p.notes[k])
	}
	for m, why := range p.refused {
		c.warnOnce("fan-mode "+string(m)+" "+why, "fan mode %s not offered: %s", m, why)
	}
	if len(p.floors) == 0 {
		if fs != nil && len(p.refused) == 0 {
			c.warnOnce("fan-mode", "fan mode not offered: %s", fs.why())
		}
		return
	}
	for m := range p.floors {
		sys.FanModes = append(sys.FanModes, m)
	}
	sort.Slice(sys.FanModes, func(i, j int) bool { return sys.FanModes[i] < sys.FanModes[j] })
	m, pmon := fs.mode(p.floors)
	if !pmon {
		c.warnOnce("fan-pmon", "pmon's /etc/fancontrol could not be read (docker exec pmon); the fan mode is read from the platform files only")
	}
	// A table with the die is that mode only with its input in place: the
	// helper installed and running with a fresh reading, the poller on and
	// saved. Anything missing reads as no mode, so the loop writes it.
	if m != "" && p.floors[m]["MAXAGE"] != "" {
		if _, gaps, _ := fs.dieSteps(); len(gaps) > 0 {
			c.warnOnce("fan-die-gaps "+strings.Join(gaps, "; "), "fan mode %s: the switch chip's temperature input lacks %s; it is put in place", m, strings.Join(gaps, ", "))
			m = ""
		}
	}
	sys.FanMode = m
}

// fanCommand runs fanScript (stdin).
const fanCommand = "bash -s -- disunified-fancontrol"

// fanScript sets fl on every PWM of the platform's fancontrol-<airflow>
// (written only if it changes, through a temporary file moved into place),
// copies it over fancontrol and into pmon, and restarts fancontrol there.
// Nothing is written unless pmon can read every sensor the table names
// (fancontrol would end at its file check and leave the fans at full), nor
// a table of several sensors unless pmon's fancontrol says it takes them
// (MULTISENSOR=1): a stock one refuses the file at start.
//
// After the restart exactly one fancontrol must run, with the pid file
// naming it. thermalctld runs "service fancontrol start" every minute
// while every sensor is good and "stop" over a high threshold, both by
// that pid file: a restart that crosses its minute, or one made after the
// policy brought fancontrol back outside supervisord, leaves two that
// overwrite each other's PWMs (seen 2026-11-24), and the policy's stop
// then ends only one. A stray is ended and the pid file put back.
func fanScript(fs *fanState, fl fanFloor, pre []string) string {
	dir := "/usr/share/sonic/device/" + fs.Platform
	w := map[string]string{}
	for k, v := range fl {
		w[k] = v
	}
	// A MAXAGE line the table no longer sets goes ("" removes the line).
	if fl["MAXAGE"] == "" {
		for _, f := range fs.Files {
			if _, ok := f["MAXAGE"]; ok {
				w["MAXAGE"] = ""
			}
		}
	}
	vals, _ := json.Marshal(w)
	var b strings.Builder
	b.WriteString("set -e\n")
	for _, s := range pre {
		b.WriteString(s + "\n")
	}
	b.WriteString("d=" + dir + "\n")
	b.WriteString("src=\"$d/fancontrol-" + fs.Airflow + "\"\n")
	for _, f := range fl.files() {
		if f == fanDieFile {
			b.WriteString(dieWait())
			continue
		}
		b.WriteString("docker exec pmon sh -c 't=$(cat " + f + ") && [ \"$t\" -gt 0 ]' || { echo 'pmon cannot read the fan sensor " + f + "' >&2; exit 1; }\n")
	}
	if len(fl.files()) > 1 {
		b.WriteString("docker exec pmon grep -q '^MULTISENSOR=1$' /usr/sbin/fancontrol || { echo \"pmon's fancontrol follows one sensor per PWM (no MULTISENSOR=1)\" >&2; exit 1; }\n")
	}
	b.WriteString(`sudo python3 - "$src" <<'DISUNIFIED_FANCONTROL'` + "\n")
	b.WriteString(`import os, sys, tempfile
path = sys.argv[1]
vals = ` + string(vals) + `
with open(path) as f:
    old = f.read()
out = []
seen = set()
pwms = []
for line in old.split("\n"):
    k, eq, rest = line.partition("=")
    if eq and k == "FCTEMPS":
        pwms = [t.partition("=")[0] for t in rest.split()]
    if eq and k in vals:
        seen.add(k)
        if vals[k] == "":
            continue
        line = k + "=" + " ".join(t.partition("=")[0] + "=" + vals[k] for t in rest.split())
    out.append(line)
add = [k + "=" + " ".join(p + "=" + vals[k] for p in pwms) for k in sorted(vals) if vals[k] and k not in seen]
if add:
    while out and out[-1] == "":
        out.pop()
    out += add + [""]
new = "\n".join(out)
if new != old:
    fd, tmp = tempfile.mkstemp(dir=os.path.dirname(path), prefix=".fancontrol.")
    with os.fdopen(fd, "w") as f:
        f.write(new)
    os.chmod(tmp, 0o644)
    os.replace(tmp, path)
`)
	b.WriteString("DISUNIFIED_FANCONTROL\n")
	b.WriteString("sudo cp \"$src\" \"$d/fancontrol\"\n")
	b.WriteString("docker cp \"$d/fancontrol\" pmon:/etc/fancontrol\n")
	b.WriteString("docker exec pmon supervisorctl restart fancontrol\n")
	b.WriteString(`docker exec -i pmon python3 - <<'DISUNIFIED_FANCONTROL_ONE'` + "\n")
	b.WriteString(fanOneScript)
	b.WriteString("DISUNIFIED_FANCONTROL_ONE\n")
	return b.String()
}

// fanOneScript runs in pmon after the restart: the fancontrol processes
// that are not another one's child (the script forks for every pipeline)
// must be supervisord's alone. Any other is ended (it sets the fans to
// full and removes the pid file on its way out; the remaining one writes
// its PWMs again within its 2 s interval), and the pid file names
// supervisord's.
const fanOneScript = `import os, signal, subprocess, sys, time
def tops():
    procs = {}
    for p in os.listdir("/proc"):
        if not p.isdigit():
            continue
        try:
            with open("/proc/%s/cmdline" % p, "rb") as f:
                args = f.read().split(b"\0")
            with open("/proc/%s/stat" % p) as f:
                parent = f.read().rsplit(")", 1)[1].split()[1]
        except OSError:
            continue
        if len(args) > 1 and args[1] == b"/usr/sbin/fancontrol":
            procs[p] = parent
    return sorted(p for p in procs if procs[p] not in procs)
own = subprocess.run(["supervisorctl", "pid", "fancontrol"], stdout=subprocess.PIPE).stdout.decode().strip()
for _ in range(5):
    strays = [p for p in tops() if p != own]
    if not strays:
        break
    for p in strays:
        try:
            os.kill(int(p), signal.SIGTERM)
        except OSError:
            pass
    time.sleep(2)
if tops() != [own]:
    sys.exit("fancontrol in pmon: processes %s, supervisord's is %s" % (tops(), own))
try:
    with open("/var/run/fancontrol.pid") as f:
        cur = f.read().strip()
except OSError:
    cur = ""
if cur != own:
    with open("/var/run/fancontrol.pid", "w") as f:
        f.write(own + "\n")
`

// ApplyFanMode implements devicemodel.FanModeController.
func (c *Collector) ApplyFanMode(ctx context.Context, mode devicemodel.FanMode) error {
	c.mu.Lock()
	fs := c.fan
	c.mu.Unlock()
	p := fs.plan(c.FanSet)
	fl, ok := p.floors[mode]
	if !ok {
		why := p.refused[mode]
		if why == "" {
			why = fs.why()
		}
		return fmt.Errorf("sonic: fan mode %s not offered: %s", mode, why)
	}
	var pre, gaps []string
	save := false
	if fl["MAXAGE"] != "" {
		pre, gaps, save = fs.dieSteps()
	}
	// The poller's config save writes the whole running CONFIG_DB: never
	// beside a control batch's own save.
	if save {
		unlock, err := c.lockApply(ctx)
		if err != nil {
			return fmt.Errorf("sonic: fan mode %s: %w", mode, err)
		}
		defer unlock()
	}
	if len(gaps) > 0 {
		c.Log.Printf("sonic fan mode %s: the switch chip's temperature input: %s", mode, strings.Join(gaps, ", "))
	}
	if m, _ := fs.mode(p.floors); m == mode {
		if len(pre) == 0 {
			return nil
		}
		if _, err := c.run(ctx, fanDieCommand, "set -e\n"+strings.Join(pre, "\n")+"\n"); err != nil {
			return fmt.Errorf("sonic: fan mode %s: the switch chip's temperature input: %w", mode, err)
		}
		return nil
	}
	c.Log.Printf("sonic fan mode %s: fancontrol-%s %s on every PWM, copied over fancontrol and into pmon, fancontrol restarted", mode, fs.Airflow, fl)
	if _, err := c.run(ctx, fanCommand, fanScript(fs, fl, pre)); err != nil {
		return fmt.Errorf("sonic: fan mode %s: %w", mode, err)
	}
	return nil
}
