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
// pmon. fancontrol follows one temperature per PWM; a mode names that
// sensor, the ramp over it and the floor. The Celestica DX010
// (x86_64-cel_seastone-r0) is the one platform with measured tables:
//
//   - Default is the platform's own table (2017, pwmconfig): the intake
//     sensor, the ramp from 26 °C to full at 45 °C, never below 35 %
//     (PWM 89), hysteresis 3 °C.
//   - Quiet follows the board sensor beside the switch chip (the
//     platform's "ASIC temp sensor", an lm75; not the die, whose own
//     monitors read about 25 °C above it): 25 % (PWM 64) until it reads
//     61 °C, full at 68 °C (the platform's high threshold for it is 70,
//     where its thermal policy stops fancontrol for full speed; 75 is a
//     power cycle), hysteresis 1 °C. Until 2026-11-25 Quiet followed the
//     intake too (floor to 35 °C): with the rack at an intake of 33 °C the
//     fans sat on the floor while that sensor read 68 °C. The ramp is
//     steep, so its start is in effect the temperature the fans hold; 61
//     is the lowest start that leaves them on the floor in a cool room,
//     not a figure from the chip's specification (none was read).
//
// Each mode's floor is the operator's to set, in percent of full duty
// (options.fan_floor_default, options.fan_floor_quiet), from fanFloorMin
// to 100. Never lower: 15 % ran the ASIC past 62 °C on the bench without
// levelling, and 20 % is what 0012's images boot at. So is each mode's
// ramp, in °C at its sensor (options.fan_ramp_default, fan_ramp_quiet:
// "<start>-<full>"), within the table's limits: full speed is reached
// under the sensor's high threshold, and the ramp spans fanRampSpanMin
// degrees or more.
//
// How this fancontrol ramps (pmon's /usr/sbin/fancontrol, read and run
// against a temperature sweep 2026-11-25): warming, the duty stays on the
// floor up to MINTEMP and then follows the line to MAXPWM at MAXTEMP;
// cooling, it follows the same line THYST degrees behind (full until
// MAXTEMP-THYST, the floor at MINTEMP-THYST). MINSTOP is read and not
// used. A sensor that cannot be read ends fancontrol with the fans at
// full.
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

// fanTable is a mode's table on a platform: the sensor every PWM follows
// (the i2c device of an lm75), the ramp over it in °C, the hysteresis, and
// the floor in percent of full duty. StartMin and FullMax bound an
// operator's ramp: FullMax is under the sensor's high threshold.
type fanTable struct {
	Sensor            string
	Start, Full, Hyst int
	Pct               int
	StartMin, FullMax int
}

// fanPlatforms are the platforms with measured tables, by airflow.
var fanPlatforms = map[string]map[string]map[devicemodel.FanMode]fanTable{
	"x86_64-cel_seastone-r0": {
		"F2B": {
			// The intake (front-panel sensor 1; high threshold 50).
			devicemodel.FanModeDefault: {Sensor: "5-0048", Start: 26, Full: 45, Hyst: 3, Pct: 35, StartMin: 20, FullMax: 48},
			// The board sensor beside the switch chip (the platform's high
			// threshold 70). A start under what the floor reaches only runs
			// the fans above the floor in every room.
			devicemodel.FanModeQuiet: {Sensor: "7-004a", Start: 61, Full: 68, Hyst: 1, Pct: 25, StartMin: 40, FullMax: 68},
		},
	},
}

// fanSet is what an operator set for a mode; a zero field is the table's.
type fanSet struct{ Pct, Start, Full int }

// fanKeys are the fancontrol lines a mode sets on every PWM, in the order
// they are logged.
var fanKeys = []string{"FCTEMPS", "MINTEMP", "MAXTEMP", "THYST", "MINSTOP", "MINPWM"}

// fanFloor is what a mode sets on every PWM: fanKeys' values.
type fanFloor map[string]string

func (fl fanFloor) String() string {
	var b strings.Builder
	for i, k := range fanKeys {
		if i > 0 {
			b.WriteString(" ")
		}
		b.WriteString(k + " " + fl[k])
	}
	return b.String()
}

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
// °C at the mode's sensor, zeros for unset. It must fit every platform's
// table for the mode (there is one), so a ramp that would reach full speed
// only past the sensor's threshold is refused at start.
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
// (fan_floor_<mode>, fan_ramp_<mode>) into FanSet.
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
	return nil
}

// fanState is the collector's fancontrol section.
type fanState struct {
	Platform string
	Airflow  string
	Files    map[string]map[string]string // "fancontrol", "fancontrol-F2B", "pmon" -> key -> distinct values
}

// parseFan reads the fancontrol section; nil when the platform has no
// fancontrol (the VS, a capture from before the section).
func parseFan(body string) *fanState {
	var raw map[string]json.RawMessage
	if strings.TrimSpace(body) == "" || json.Unmarshal([]byte(body), &raw) != nil || len(raw) == 0 {
		return nil
	}
	fs := &fanState{Files: map[string]map[string]string{}}
	for k, v := range raw {
		switch k {
		case "platform":
			_ = json.Unmarshal(v, &fs.Platform)
		case "airflow":
			_ = json.Unmarshal(v, &fs.Airflow)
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

// floors are the modes this switch can be set to with each one's lines
// (the platform's table, with the operator's floor and ramp from set), nil
// when none: an unmeasured platform or airflow, or the direction file
// missing.
func (fs *fanState) floors(set map[devicemodel.FanMode]fanSet) map[devicemodel.FanMode]fanFloor {
	if fs == nil || fs.Files["fancontrol-"+fs.Airflow] == nil {
		return nil
	}
	tables := fanPlatforms[fs.Platform][fs.Airflow]
	if tables == nil {
		return nil
	}
	out := map[devicemodel.FanMode]fanFloor{}
	for m, t := range tables {
		if o := set[m]; o.Pct != 0 {
			t.Pct = o.Pct
		}
		if o := set[m]; o.Start != 0 || o.Full != 0 {
			t.Start, t.Full = o.Start, o.Full
		}
		out[m] = fanFloor{
			"FCTEMPS": fanSensorFile(t.Sensor),
			"MINTEMP": strconv.Itoa(t.Start),
			"MAXTEMP": strconv.Itoa(t.Full),
			"THYST":   strconv.Itoa(t.Hyst),
			"MINSTOP": fanPWM(t.Pct),
			"MINPWM":  fanPWM(t.Pct),
		}
	}
	return out
}

// why says what floors() found missing, for the refusal.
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
	}
	return "fancontrol-" + fs.Airflow + " is missing"
}

// modeOf is the mode a file's lines match, "" for none. A file without one
// of the lines (a table with no THYST) matches nothing.
func modeOf(floors map[devicemodel.FanMode]fanFloor, f map[string]string) devicemodel.FanMode {
	for m, fl := range floors {
		match := true
		for _, k := range fanKeys {
			if v, ok := f[k]; !ok || v != fl[k] {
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
	floors := fs.floors(c.FanSet)
	if floors == nil {
		if fs != nil {
			c.warnOnce("fan-mode", "fan mode not offered: %s", fs.why())
		}
		return
	}
	for m := range floors {
		sys.FanModes = append(sys.FanModes, m)
	}
	sort.Slice(sys.FanModes, func(i, j int) bool { return sys.FanModes[i] < sys.FanModes[j] })
	m, pmon := fs.mode(floors)
	if !pmon {
		c.warnOnce("fan-pmon", "pmon's /etc/fancontrol could not be read (docker exec pmon); the fan mode is read from the platform files only")
	}
	sys.FanMode = m
}

// fanCommand runs fanScript (stdin).
const fanCommand = "bash -s -- disunified-fancontrol"

// fanScript sets fl on every PWM of the platform's fancontrol-<airflow>
// (written only if it changes, through a temporary file moved into place),
// copies it over fancontrol and into pmon, and restarts fancontrol there.
// Nothing is written unless pmon can read the sensor the table names:
// fancontrol would end at its file check and leave the fans at full.
//
// After the restart exactly one fancontrol must run, with the pid file
// naming it. thermalctld runs "service fancontrol start" every minute
// while every sensor is good and "stop" over a high threshold, both by
// that pid file: a restart that crosses its minute, or one made after the
// policy brought fancontrol back outside supervisord, leaves two that
// overwrite each other's PWMs (seen 2026-11-24), and the policy's stop
// then ends only one. A stray is ended and the pid file put back.
func fanScript(fs *fanState, fl fanFloor) string {
	dir := "/usr/share/sonic/device/" + fs.Platform
	vals, _ := json.Marshal(map[string]string(fl))
	var b strings.Builder
	b.WriteString("set -e\n")
	b.WriteString("d=" + dir + "\n")
	b.WriteString("src=\"$d/fancontrol-" + fs.Airflow + "\"\n")
	b.WriteString("docker exec pmon sh -c 't=$(cat " + fl["FCTEMPS"] + ") && [ \"$t\" -gt 0 ]' || { echo 'pmon cannot read the fan sensor " + fl["FCTEMPS"] + "' >&2; exit 1; }\n")
	b.WriteString(`sudo python3 - "$src" <<'DISUNIFIED_FANCONTROL'` + "\n")
	b.WriteString(`import os, sys, tempfile
path = sys.argv[1]
vals = ` + string(vals) + `
with open(path) as f:
    old = f.read()
out = []
for line in old.split("\n"):
    k, eq, rest = line.partition("=")
    if eq and k in vals:
        line = k + "=" + " ".join(t.partition("=")[0] + "=" + vals[k] for t in rest.split())
    out.append(line)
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
	fl, ok := fs.floors(c.FanSet)[mode]
	if !ok {
		return fmt.Errorf("sonic: fan mode %s not offered: %s", mode, fs.why())
	}
	c.Log.Printf("sonic fan mode %s: fancontrol-%s %s on every PWM, copied over fancontrol and into pmon, fancontrol restarted", mode, fs.Airflow, fl)
	if _, err := c.run(ctx, fanCommand, fanScript(fs, fl)); err != nil {
		return fmt.Errorf("sonic: fan mode %s: %w", mode, err)
	}
	return nil
}
