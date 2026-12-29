package sonic

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

var fanValsRe = regexp.MustCompile(`(?m)^vals = (\{.*\})$`)

// applyFan models fanScript on the capture's fancontrol section: the
// direction file takes the script's values, fancontrol and pmon's copy
// become that file, as the script's cp and docker cp make them. A table of
// several sensors is refused, as the script refuses it, unless the section
// says pmon's fancontrol takes them.
func (f *FixtureRunner) applyFan(script string) error {
	m := fanValsRe.FindStringSubmatch(script)
	if m == nil {
		return fmt.Errorf("fan script without its values")
	}
	var vals map[string]string
	if err := json.Unmarshal([]byte(m[1]), &vals); err != nil {
		return err
	}
	body := sections(f.Fixture)["fancontrol"]
	var sec map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &sec); err != nil || len(sec) == 0 {
		return fmt.Errorf("cp: cannot stat fancontrol: no such file")
	}
	// The die input's steps run first, as in the script.
	if err := f.applyDie(script); err != nil {
		return err
	}
	body = sections(f.Fixture)["fancontrol"]
	sec = nil
	_ = json.Unmarshal([]byte(body), &sec)
	var airflow, multi, age string
	_ = json.Unmarshal(sec["airflow"], &airflow)
	_ = json.Unmarshal(sec["pmon_multisensor"], &multi)
	_ = json.Unmarshal(sec["pmon_sensorage"], &age)
	// The script's checks before a table with a sensor that has an age:
	// pmon's fancontrol takes one, and the die's file is fresh.
	if vals["MAXAGE"] != "" {
		if !strings.Contains(script, "grep -q '^SENSORAGE=1$' /usr/sbin/fancontrol") || !strings.Contains(script, "cat "+fanDieFile) {
			return fmt.Errorf("fan script writes a table with the die without checking pmon's fancontrol and the die's file")
		}
		if age != "yes" {
			return fmt.Errorf("pmon's fancontrol takes no sensor with an age (no SENSORAGE=1)")
		}
		var h dieHelper
		_ = json.Unmarshal(sec["asic_helper"], &h)
		fs := &fanState{Helper: &h}
		if !fs.dieFresh() {
			return fmt.Errorf("pmon has no fresh switch chip temperature in %s after %d s (poller, helper)", fanDieFile, fanDieWait)
		}
	}
	// The script's check before it writes a table of several sensors.
	if strings.Contains(vals["FCTEMPS"], "+") && multi != "yes" {
		return fmt.Errorf("pmon's fancontrol follows one sensor per PWM (no MULTISENSOR=1)")
	}
	if strings.Contains(vals["FCTEMPS"], "+") && !strings.Contains(script, "grep -q '^MULTISENSOR=1$' /usr/sbin/fancontrol") {
		return fmt.Errorf("fan script writes a table of several sensors without checking pmon's fancontrol")
	}
	if !strings.Contains(script, `src="$d/fancontrol-`+airflow+`"`) {
		return fmt.Errorf("fan script writes the wrong direction file (airflow %s)", airflow)
	}
	var src map[string]string
	if err := json.Unmarshal(sec["fancontrol-"+airflow], &src); err != nil {
		return fmt.Errorf("no fancontrol-%s", airflow)
	}
	for k, v := range vals {
		if v == "" {
			delete(src, k) // the script drops the line
			continue
		}
		src[k] = v
	}
	b := json.RawMessage(pyDict(src)) // json.dumps(sort_keys=True)'s layout, as collect.py prints it
	for _, n := range []string{"fancontrol-" + airflow, "fancontrol", "pmon"} {
		sec[n] = b
	}
	f.setRaw("fancontrol", sec)
	return nil
}

// setRaw re-renders a section of JSON values in collect.py's dump layout.
func (f *FixtureRunner) setRaw(name string, sec map[string]json.RawMessage) {
	keys := make([]string, 0, len(sec))
	for k := range sec {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString("{")
	for i, k := range keys {
		if i == 0 {
			b.WriteString("\n")
		} else {
			b.WriteString(",\n")
		}
		kj, _ := json.Marshal(k)
		b.Write(kj)
		b.WriteString(": ")
		b.Write(sec[k])
	}
	b.WriteString("\n}\n")
	head := "@@@ " + name + "\n"
	i := strings.Index(f.Fixture, head)
	if i < 0 {
		return
	}
	rest := f.Fixture[i+len(head):]
	j := strings.Index(rest, "@@@ ")
	if j < 0 {
		return
	}
	f.Fixture = f.Fixture[:i] + head + b.String() + rest[j:]
}

var (
	dieHsetRe    = regexp.MustCompile(`(?m)^sudo sonic-db-cli CONFIG_DB hset 'ASIC_SENSORS\|(\w+)' (\w+) (\w+) >/dev/null$`)
	dieInstallRe = regexp.MustCompile(`(?m)^t=\$\(mktemp\) && echo (\S+) \| base64 -d > "\$t" && sudo install -D -m \d+ "\$t" (\S+)\.new && sudo sync \S+ && sudo mv -f \S+ \S+ && rm -f "\$t" \|\| \{ rm -f "\$t"; exit 1; \}$`)
)

// applyDie models the die input's steps in a fan script (fan_die.go) on the
// capture's fancontrol section: the helper's files take the sha256 of what
// was installed, the poller's rows what was set (running) and, after
// `config save`, saved too; a restarted helper runs and, with the poller on
// and the chip's monitors in STATE_DB, holds the highest of the capture's
// ASIC_TEMPERATURE_INFO fields read at the section's time. A helper
// restarted without that writes no file, as asic-temp.py does not.
func (f *FixtureRunner) applyDie(script string) error {
	var sec map[string]json.RawMessage
	if err := json.Unmarshal([]byte(f.sections()["fancontrol"]), &sec); err != nil || len(sec) == 0 {
		return nil
	}
	var h dieHelper
	var p diePoller
	monitors := -1
	_ = json.Unmarshal(sec["asic_helper"], &h)
	_ = json.Unmarshal(sec["asic_poller"], &p)
	_ = json.Unmarshal(sec["asic_monitors"], &monitors)
	changed := false
	for _, m := range dieInstallRe.FindAllStringSubmatch(script, -1) {
		body, err := base64.StdEncoding.DecodeString(m[1])
		if err != nil {
			return err
		}
		if h.Files == nil {
			h.Files = map[string]string{}
		}
		h.Files[m[2]] = sha(string(body))
		changed = true
	}
	for _, m := range dieHsetRe.FindAllStringSubmatch(script, -1) {
		if p.Running == nil {
			p.Running = map[string]string{}
		}
		p.Running[m[2]] = m[3]
		changed = true
	}
	if strings.Contains(script, "\nsudo config save -y >/dev/null\n") {
		f.DieSaves++
		p.Saved = map[string]string{}
		for k, v := range p.Running {
			p.Saved[k] = v
		}
		changed = true
	}
	if strings.Contains(script, "\nsudo systemctl restart disunified-asic-temp\n") {
		if h.Files[asicTempPath] == "" || h.Files[asicTempUnitPath] == "" {
			return fmt.Errorf("Failed to restart disunified-asic-temp.service: Unit disunified-asic-temp.service not found.")
		}
		h.Service = "active"
		h.File = nil
		if monitors > 0 && p.Running["admin_status"] == "enable" {
			var asic map[string]map[string]string
			_ = json.Unmarshal([]byte(f.sections()["asic_temp"]), &asic)
			best := 0
			for _, fields := range asic {
				for k, v := range fields {
					if n, err := strconv.Atoi(v); err == nil && n > best && (k == "maximum_temperature" || strings.HasPrefix(k, "temperature_")) {
						best = n
					}
				}
			}
			if best > 0 {
				h.File = []string{strconv.FormatInt(h.Now, 10), strconv.Itoa(best * 1000)}
			}
		}
		changed = true
	}
	if !changed {
		return nil
	}
	hb, _ := json.Marshal(h)
	pb, _ := json.Marshal(p)
	sec["asic_helper"] = hb
	sec["asic_poller"] = pb
	f.setRaw("fancontrol", sec)
	return nil
}
