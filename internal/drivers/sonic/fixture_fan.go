package sonic

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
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
	var airflow, multi string
	_ = json.Unmarshal(sec["airflow"], &airflow)
	_ = json.Unmarshal(sec["pmon_multisensor"], &multi)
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
