// Package apcups presents an APC Smart-UPS as an adopted UniFi UPS, read over
// Modbus TCP from the unit's own SmartConnect Ethernet port -- no management
// card, no serial cable. Written against an SMTL1500RM3UC (UPS ID 1026,
// firmware UPS 15.5); fixtures in docs/fixtures/apc-smtl-15.5.
//
// It reports load, power, battery state and the unit's outlet groups, and
// can switch a switched group from the controller's outlet editor when the
// operator turns control on (control.outlets). The Main group is never
// commanded. The write path is unit-tested byte-exact against NUT's
// apc_modbus encoding and has not been exercised against the unit (Clint's
// decision, 2026-09-26). See docs/drivers/apc-ups.md.
package apcups

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// Driver is the APC Smart-UPS (Modbus TCP) driver.
//
// Config: url = the SmartConnect port's address or DNS name (host or
// host:502; a scheme is accepted and ignored). The port has no credentials:
// the device entry needs auth: none. Prefer the name the gateway keeps for
// the unit's DHCP lease over the address: it follows the lease when the
// address changes, and the bridge reports whatever it resolves to each
// cycle (docs/drivers/apc-ups.md §7). Options:
//
//	mac      the SmartConnect port's MAC address, reported as the device's
//	         own. Modbus does not expose it; the controller already lists it
//	         as a client, and adopting a device under its own MAC replaces
//	         that client record (and any fixed-IP reservation on it). Without
//	         it a stable locally-administered address is derived from the serial.
//	netmask      overrides of the unit's network mask (dotted), its
//	gateway      gateway and the gateway's L2 address. Modbus carries no IP
//	gateway_mac  configuration, and the controller reads these when it
//	             places a device (docs/topology-placement.md), so without
//	             them the mask and gateway come from the controller's network
//	             list (the network holding the unit's address) and the MAC
//	             from the bridge's own neighbour table when the bridge has an
//	             address on that network; a bridge on another segment reports
//	             no gateway MAC unless gateway_mac is set
//	             (docs/drivers/apc-ups.md §14).
//	shed_on_battery_after  a duration, e.g. 30s: make every switched outlet
//	         group shed its load (turn itself off) once the unit has been on
//	         battery this long, returning on its own when mains is back. The
//	         policy is written to the unit at start only when it differs
//	         (LoadShedConfigSetting_BF + LoadShedTimeOnBatterySetting),
//	         read back, and logged. "never" clears each switched group's
//	         time-on-battery condition instead, so no group turns itself off
//	         for having been on battery (its other conditions are left).
//	         Absent = the unit's policy is left as it is. The Main group is
//	         never written.
//	low_runtime   a duration: the power-event log calls runtime remaining
//	         below this a low battery even before the unit signals one
//	         (default 2m; the unit's own low-runtime warning counts as well)
//	load_alarm_w  watts: output power at or above this is logged as an
//	         overload even before the unit signals one (default: the rating)
//	load_clear_w  watts: such an overload clears only below this (default:
//	         95 % of load_alarm_w)
//	load_alarm_after  a duration: the load must stay at or above
//	         load_alarm_w this long before it is an overload (default 0: the
//	         first poll); the unit's own overload flag is never delayed
//	load_clear_after  a duration: the load must stay below load_clear_w
//	         this long before the overload clears (default 0: two polls)
//	         -- the overload lines and the controller's overload alarm
//	         (bms_run_anomaly) follow the same debounced state
//	overload_alarm  "load" (default): the controller is told of an overload
//	         from the held load as well as the unit's own; "unit": only of
//	         the unit's own overload flag, the load's being logged only
//	unit_id  Modbus unit id (default 1)
//	timeout  per-request response timeout (default 3s)
//
// Modbus must first be enabled on the unit's display: Configuration -> Menu
// Type -> Advanced, then Configuration -> Modbus. It ships disabled.
type Driver struct{}

func init() { devicemodel.RegisterDriver(Driver{}) }

func (Driver) Name() string { return "apc-ups" }

func (Driver) Describe() string {
	return "APC Smart-UPS over Modbus TCP on its SmartConnect port (load, power, battery; switches the outlet groups); verified on SMTL1500RM3UC / UPS 15.5"
}

// Open builds the Modbus client and the collector; Start then reads the
// whole unit once, so an unreachable port or Modbus left disabled fails here.
func (Driver) Open(ctx context.Context, cfg devicemodel.DriverConfig) (devicemodel.Device, error) {
	addr := strings.TrimSpace(cfg.URL)
	if addr == "" {
		addr = cfg.Options["host"]
	}
	if addr == "" {
		return nil, errors.New("apc-ups: set url: the UPS's SmartConnect address")
	}
	addr = stripScheme(addr)
	if addr == "" {
		return nil, fmt.Errorf("apc-ups: could not read a host out of url %q", cfg.URL)
	}
	m := NewModbus(addr)
	if v := cfg.Options["unit_id"]; v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 0 || n > 255 {
			return nil, fmt.Errorf("apc-ups: unit_id must be 0..255, got %q", v)
		}
		m.UnitID = byte(n)
	}
	if v := cfg.Options["timeout"]; v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return nil, fmt.Errorf("apc-ups: timeout %q: %w", v, err)
		}
		m.Timeout = d
	}
	c := NewCollector(m)
	c.SetOptions(m.Addr, cfg.Options)
	if v := cfg.Options["shed_on_battery_after"]; v == "never" {
		c.ShedNeverOnBattery = true
	} else if v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 || d > maxShedOnBattery {
			return nil, fmt.Errorf("apc-ups: shed_on_battery_after must be \"never\" or a duration from 1s to %s, got %q", maxShedOnBattery, v)
		}
		c.ShedOnBatteryAfter = d.Round(time.Second)
	}
	if v := cfg.Options["low_runtime"]; v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("apc-ups: low_runtime must be a positive duration, got %q", v)
		}
		c.PowerEventSettings.LowRuntime = d
	}
	if v := cfg.Options["load_alarm_w"]; v != "" {
		w, err := strconv.ParseFloat(v, 64)
		if err != nil || w <= 0 {
			return nil, fmt.Errorf("apc-ups: load_alarm_w must be a positive number of watts, got %q", v)
		}
		c.PowerEventSettings.LoadAlarmW = w
	}
	if v := cfg.Options["load_clear_w"]; v != "" {
		w, err := strconv.ParseFloat(v, 64)
		if err != nil || w <= 0 {
			return nil, fmt.Errorf("apc-ups: load_clear_w must be a positive number of watts, got %q", v)
		}
		if a := c.PowerEventSettings.LoadAlarmW; a > 0 && w > a {
			return nil, fmt.Errorf("apc-ups: load_clear_w %q is above load_alarm_w %v: an overload would clear while still alarmed", v, a)
		}
		c.PowerEventSettings.LoadClearW = w
	}
	switch v := cfg.Options["overload_alarm"]; v {
	case "", "load":
	case "unit":
		c.PowerEventSettings.UnitOverloadOnly = true
	default:
		return nil, fmt.Errorf("apc-ups: overload_alarm must be \"load\" or \"unit\", got %q", v)
	}
	for key, dst := range map[string]*time.Duration{
		"load_alarm_after": &c.PowerEventSettings.LoadAlarmAfter,
		"load_clear_after": &c.PowerEventSettings.LoadClearAfter,
	} {
		if v := cfg.Options[key]; v != "" {
			d, err := time.ParseDuration(v)
			if err != nil || d < 0 {
				return nil, fmt.Errorf("apc-ups: %s must be a duration such as 5m, got %q", key, v)
			}
			*dst = d
		}
	}
	return c, nil
}

// stripScheme accepts the address with or without a scheme, path or port.
func stripScheme(s string) string {
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	s = strings.TrimSuffix(s, "/")
	if h, _, ok := strings.Cut(s, "/"); ok {
		s = h
	}
	return s
}

// Compile-time checks: a collect device that switches outlet groups and
// nothing else. Deliberately not a Controller (no ports to configure), not
// a Rebooter (a UPS reboot is the rack), not an AddressController (Modbus
// carries no IP configuration).
var (
	_ devicemodel.Driver           = Driver{}
	_ devicemodel.Device           = (*Collector)(nil)
	_ devicemodel.Capable          = (*Collector)(nil)
	_ devicemodel.OutletController = (*Collector)(nil)
	_ devicemodel.OutletCycler     = (*Collector)(nil)
	_ devicemodel.OutletPlanner    = (*Collector)(nil)
	_ devicemodel.PowerEventSource = (*Collector)(nil)
	_ devicemodel.SiteNetworkUser  = (*Collector)(nil)
)
