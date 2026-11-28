package sonic

import (
	_ "embed"
	"fmt"
	"strconv"
	"strings"
)

// The switch chip's own temperature as Quiet's sixth input
// (docs/drivers/sonic.md §11.15, 2026-11-27). The board sensor the platform
// calls the "ASIC temp sensor" is an lm75 beside the chip; the chip's eight
// die monitors read 20-25 °C above it, by a gap that moves with the fans
// and the load. Clint's rule for the die is the board sensors' rule: the
// fans at 100 % exactly on its limit (options.fan_die_full, 100 °C unless
// set), the ramp the chip sensor's span under it, the same hysteresis and
// floor.
//
// The reading is orchagent's: its ASIC sensors poller (CONFIG_DB
// ASIC_SENSORS, off on the image; the driver turns it on every 10 s and
// saves it) writes STATE_DB ASIC_TEMPERATURE_INFO, eight temperature_N and
// maximum_temperature, whole degrees. fancontrol reads files, so a small
// helper of the driver's (asic-temp.py, run by systemd as
// disunified-asic-temp beside disunified-l2d) copies each poll's highest
// field, with the poll's time, into a tmpfs file pmon sees read-only. The
// kit's fancontrol (sonic-buildimage 0017, SENSORAGE=1) takes a MAXAGE per
// sensor: while that file is missing, not a reading above 0 or older than
// fanDieMaxAge, the die asks for full speed. So the fans go to full when the
// poller stops, the database or orchagent goes away, the helper dies or the
// bridge is gone and someone turns the poller off, and they follow the
// table again from the next reading. The bridge's loop (an inform every
// 65-80 s, stopped during a package upgrade) is never the copier.
//
// Without temperature_N fields (another SAI) or without 0017's marker, the
// table is the five board sensors', as before, logged once.

var (
	//go:embed asic-temp.py
	asicTempScript string
	//go:embed disunified-asic-temp.service
	asicTempUnit string
)

const (
	asicTempPath     = "/usr/local/sbin/disunified-asic-temp"
	asicTempUnitPath = "/etc/systemd/system/disunified-asic-temp.service"
	// fanDieFile is the helper's file, the same path on the host and in
	// pmon (/var/run/platform_cache is a host tmpfs directory pmon.sh
	// mounts read-only).
	fanDieFile = "/var/run/platform_cache/disunified/asic-temp"
	// fanDieInterval is the poller's interval the driver keeps, in s.
	fanDieInterval = 10
	// fanDieMaxAge is the oldest reading fancontrol follows, in s: three
	// polls. The polls land 10.0 s apart (measured), and fancontrol reads
	// every 2 s, so a fresh reading is at most 12 s old; 30 s lets two
	// polls go missing (an orchagent busy with a long batch) before the
	// fans go to full, and no more.
	fanDieMaxAge = 30
	// fanDieWait is how long the table's write waits for a fresh reading
	// after the helper and the poller are in place, in s.
	fanDieWait = 40

	// The die's limit an operator may set (options.fan_die_full), °C.
	// 100 by default (Clint, 2026-11-28, after 23 h on the DX010 at 100):
	// one under the 101 that the OCP Wedge100S spec gives this chip (§6.3's
	// stabilised target at least 8 % under the maximum, §6.5 Table 9's
	// 110 °C junction maximum), five over Arista's overheat alarm on the
	// same chip (95). docs/drivers/sonic.md §11.15.
	fanDieFullDefault = 100
	fanDieFullMin     = 86
	fanDieFullMax     = 105

	// fanDieCommand runs the helper's and the poller's steps alone, when
	// the table itself is already in place.
	fanDieCommand = "bash -s -- disunified-asic-temp"
)

// fanDieOption reads options.fan_die_full: whole °C, fanDieFullMin to
// fanDieFullMax; 0 for unset.
func fanDieOption(v string) (int, error) {
	v = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(v), "C"))
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < fanDieFullMin || n > fanDieFullMax {
		return 0, fmt.Errorf("sonic: fan_die_full must be whole degrees C from %d to %d (the switch chip's temperature at which Quiet runs the fans at full; its junction maximum is 110 C), got %q", fanDieFullMin, fanDieFullMax, v)
	}
	return n, nil
}

// diePoller is the ASIC sensors poller's CONFIG_DB rows, running and saved:
// field (admin_status, interval) -> value.
type diePoller struct {
	Running map[string]string `json:"running"`
	Saved   map[string]string `json:"saved"`
}

// dieHelper is the helper's installation and its file as collect.py read
// them: each file's sha256 ("" when absent), the unit's state, the file's
// two lines (the reading's time and the reading; nil when absent) and the
// switch's time at the read.
type dieHelper struct {
	Files   map[string]string `json:"files"`
	Service string            `json:"service"`
	File    []string          `json:"file"`
	Now     int64             `json:"now"`
}

// diePollerWant is the poller as the driver keeps it.
var diePollerWant = []struct{ row, field, value string }{
	{"ASIC_SENSORS_POLLER_INTERVAL", "interval", strconv.Itoa(fanDieInterval)},
	{"ASIC_SENSORS_POLLER_STATUS", "admin_status", "enable"},
}

// dieWhy says why the die cannot be one of this switch's Quiet inputs, ""
// when it can.
func (fs *fanState) dieWhy() string {
	switch {
	case fs.Monitors < 0:
		return "the collector did not read STATE_DB ASIC_TEMPERATURE_INFO (an older collect.py)"
	case fs.Monitors == 0:
		return "STATE_DB ASIC_TEMPERATURE_INFO has no temperature_N fields (a SAI that reports no die monitors)"
	case fs.SensorAge != "yes":
		return "pmon's fancontrol has no SENSORAGE=1 (an image without kit patch 0017), so it could not tell a stale reading from a fresh one"
	}
	return ""
}

// dieFresh is whether the helper's file holds a reading above 0 no older
// than fanDieMaxAge (either way) at the collect.
func (fs *fanState) dieFresh() bool {
	h := fs.Helper
	if h == nil || len(h.File) < 2 {
		return false
	}
	at, e2 := strconv.ParseInt(strings.TrimSpace(h.File[0]), 10, 64)
	v, e1 := strconv.Atoi(strings.TrimSpace(h.File[1]))
	if e1 != nil || e2 != nil || v <= 0 {
		return false
	}
	age := h.Now - at
	return age <= fanDieMaxAge && -age <= fanDieMaxAge
}

// dieFiles are the helper's files the driver installs.
func dieFiles() []struct{ path, mode, body string } {
	return []struct{ path, mode, body string }{
		{asicTempPath, "0755", asicTempScript},
		{asicTempUnitPath, "0644", asicTempUnit},
	}
}

// dieSteps are the writes that put the die's input in place: the helper's
// files where their sha256 differs, the poller's rows running and saved,
// and the helper (re)started where it does not run, was just installed or
// has no fresh reading. gaps names each thing found missing, for the log;
// save says the steps end in `config save`.
func (fs *fanState) dieSteps() (steps, gaps []string, save bool) {
	h := fs.Helper
	if h == nil {
		h = &dieHelper{}
	}
	installed := false
	for _, f := range dieFiles() {
		if h.Files[f.path] == sha(f.body) {
			continue
		}
		gaps = append(gaps, f.path)
		steps = append(steps, installFile(f.path, f.mode, f.body))
		installed = true
		if f.path == asicTempUnitPath {
			steps = append(steps, "sudo systemctl daemon-reload", "sudo systemctl enable disunified-asic-temp >/dev/null 2>&1")
		}
	}
	var p diePoller
	if fs.Poller != nil {
		p = *fs.Poller
	}
	for _, w := range diePollerWant {
		if p.Running[w.field] != w.value {
			gaps = append(gaps, fmt.Sprintf("ASIC_SENSORS|%s %s %s", w.row, w.field, w.value))
			steps = append(steps, fmt.Sprintf("sudo sonic-db-cli CONFIG_DB hset 'ASIC_SENSORS|%s' %s %s >/dev/null", w.row, w.field, w.value))
			save = true
		} else if p.Saved[w.field] != w.value {
			gaps = append(gaps, fmt.Sprintf("ASIC_SENSORS|%s %s %s in the saved config", w.row, w.field, w.value))
			save = true
		}
	}
	if save {
		steps = append(steps, "sudo config save -y >/dev/null")
	}
	fresh := fs.dieFresh()
	switch {
	case h.Service != "active":
		gaps = append(gaps, "disunified-asic-temp running")
	case !fresh:
		gaps = append(gaps, "a fresh reading in "+fanDieFile)
	}
	if installed || h.Service != "active" || !fresh {
		steps = append(steps, "sudo systemctl restart disunified-asic-temp")
	}
	return steps, gaps, save
}

// dieWait is the table write's check that pmon reads a fresh die reading
// and has 0017's fancontrol: up to fanDieWait seconds for the first, since
// the helper may have just started.
func dieWait() string {
	return fmt.Sprintf(`docker exec pmon grep -q '^SENSORAGE=1$' /usr/sbin/fancontrol || { echo "pmon's fancontrol takes no sensor with an age (no SENSORAGE=1)" >&2; exit 1; }
ok=; for i in $(seq %d); do if docker exec pmon sh -c 'set -- $(cat %s 2>/dev/null) && [ "$2" -gt 0 ] && [ $(( $(date +%%s) - $1 )) -le %d ]' 2>/dev/null; then ok=1; break; fi; sleep 1; done
[ -n "$ok" ] || { echo 'pmon has no fresh switch chip temperature in %s after %d s (poller, helper)' >&2; exit 1; }
`, fanDieWait, fanDieFile, fanDieMaxAge, fanDieFile, fanDieWait)
}
