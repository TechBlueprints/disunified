package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadExample(t *testing.T) {
	t.Setenv("DUI_DEVICE_USER", "stu")
	t.Setenv("DUI_DEVICE_PASS", "x")
	t.Setenv("DUI_APC_USER", "apc")
	t.Setenv("DUI_APC_PASS", "x")
	f, err := Load(filepath.Join("..", "..", "deploy", "config.example.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if f.Controller.Host != "192.0.2.1" || f.Controller.APIKeyEnv != "DUI_UNIFI_API_KEY" || f.Controller.Site != "default" {
		t.Errorf("controller = %+v", f.Controller)
	}
	if len(f.Devices) != 7 || f.Devices[6].Driver != "sonic" || f.Devices[6].SSH == "" || f.Devices[5].Driver != "apc-backups" || f.Devices[3].Driver != "apc-ups" || f.Devices[3].Auth != "none" || f.Devices[4].Driver != "podman" || f.Devices[1].Driver != "proxmox" || f.Devices[1].SSH == "" || f.Devices[0].Name != "arista" || f.Devices[0].Driver != "arista-eos" || f.Devices[0].Username != "stu" || f.Devices[0].Password != "x" {
		t.Errorf("devices = %+v", f.Devices)
	}
	if f.Devices[0].Model != "auto" || f.Devices[0].UDAPIVersion != "1.0.0" || f.Devices[0].Control.Ports != "all" {
		t.Errorf("device defaults = %+v", f.Devices[0])
	}
	pdu := f.Devices[2]
	if pdu.Driver != "apc-pdu" || pdu.URL != "192.0.2.20" || pdu.Control.Outlets != "all" || pdu.Username != "apc" {
		t.Errorf("pdu-1 = %+v", pdu)
	}
}

func TestLoadRejectsMissingCredentials(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	os.WriteFile(p, []byte("controller:\n  host: 192.0.2.1\ndevices:\n  - name: s\n    driver: arista-eos\n    url: https://x/command-api\n"), 0o644)
	if _, err := Load(p); err == nil {
		t.Error("url without credentials must be rejected")
	}
}

// The pre-rename "switches:" key still loads and lands in Devices.
func TestLoadAcceptsLegacySwitchesKey(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	os.WriteFile(p, []byte("controller:\n  host: 192.0.2.1\nswitches:\n  - name: s\n    driver: proxmox\n    ssh: root@node\n"), 0o644)
	f, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Devices) != 1 || f.Devices[0].Name != "s" || f.Devices[0].Driver != "proxmox" {
		t.Errorf("legacy switches: not folded into Devices: %+v", f.Devices)
	}
	if f.Switches != nil {
		t.Errorf("Switches should be cleared after folding, got %+v", f.Switches)
	}
}

// Using both keys at once is a config error, not a silent merge.
func TestLoadRejectsBothDevicesAndSwitches(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	os.WriteFile(p, []byte("controller:\n  host: 192.0.2.1\ndevices:\n  - name: a\n    driver: proxmox\n    ssh: root@a\nswitches:\n  - name: b\n    driver: proxmox\n    ssh: root@b\n"), 0o644)
	if _, err := Load(p); err == nil {
		t.Error("devices: and switches: together must be rejected")
	}
}

// A device with no credentials at all (Modbus TCP) says so explicitly; the
// guard for API endpoints that forgot theirs stays.
func TestURLWithAuthNoneNeedsNoCredentials(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte("controller:\n  host: 192.0.2.1\ndevices:\n  - name: u\n    driver: apc-ups\n    url: 192.0.2.30\n    auth: none\n"), 0o644)
	if _, err := Load(p); err != nil {
		t.Errorf("auth: none with a url must be accepted, got %v", err)
	}
}

func TestApplyTimeout(t *testing.T) {
	load := func(v string) (*File, error) {
		p := filepath.Join(t.TempDir(), "c.yaml")
		os.WriteFile(p, []byte("controller:\n  host: 192.0.2.1\ndevices:\n  - name: s\n    driver: sonic\n    ssh: admin@192.0.2.40\n    control:\n      ports: all\n      apply_timeout: \""+v+"\"\n"), 0o644)
		return Load(p)
	}
	if f, err := load("2m"); err != nil || f.Devices[0].Control.ApplyTimeout != "2m" {
		t.Errorf("apply_timeout 2m: %v", err)
	}
	for _, bad := range []string{"abc", "-5s", "0s", "90"} {
		if _, err := load(bad); err == nil {
			t.Errorf("apply_timeout %q accepted", bad)
		}
	}
}

func TestReplyLog(t *testing.T) {
	load := func(block string) (*File, error) {
		p := filepath.Join(t.TempDir(), "c.yaml")
		os.WriteFile(p, []byte("controller:\n  host: 192.0.2.1\ndevices:\n  - name: s\n    driver: sonic\n    ssh: admin@192.0.2.40\n"+block), 0o644)
		return Load(p)
	}
	// Unset: the loop's defaults (8 MB, 3 generations).
	f, err := load("")
	if err != nil {
		t.Fatal(err)
	}
	if rl := f.Devices[0].ReplyLog; rl.Bytes() != 0 || rl.Keep != 0 {
		t.Errorf("unset reply_log = %d bytes, keep %d; want 0, 0 (the loop's defaults)", rl.Bytes(), rl.Keep)
	}
	f, err = load("    reply_log:\n      max_size: 2MB\n      keep: 5\n")
	if err != nil {
		t.Fatal(err)
	}
	if rl := f.Devices[0].ReplyLog; rl.Bytes() != 2<<20 || rl.Keep != 5 {
		t.Errorf("reply_log 2MB/5 = %d bytes, keep %d", rl.Bytes(), rl.Keep)
	}
	for in, want := range map[string]int64{"off": -1, "OFF": -1, "8MB": 8 << 20, "8M": 8 << 20, "8MiB": 8 << 20, "512KB": 512 << 10, "1GB": 1 << 30, "1048576": 1 << 20, "100B": 100, " 4 kb ": 4 << 10} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"8 parsecs", "-1MB", "0", "0MB", "MB", "1.5MB", "99999999999G"} {
		if _, err := load("    reply_log:\n      max_size: \"" + bad + "\"\n"); err == nil {
			t.Errorf("reply_log.max_size %q accepted", bad)
		}
	}
	if _, err := load("    reply_log:\n      keep: -1\n"); err == nil {
		t.Error("reply_log.keep -1 accepted")
	}
}

func TestAuthRejectsUnknownValues(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte("controller:\n  host: 192.0.2.1\ndevices:\n  - name: u\n    driver: apc-ups\n    url: 192.0.2.30\n    auth: maybe\n"), 0o644)
	if _, err := Load(p); err == nil {
		t.Error("an unknown auth value must be rejected")
	}
}

// A config written when IGMP, NTP, syslog, the hostname, Restart, SSH keys
// and SNMP each had an opt-in still loads: those keys are ignored now that
// UniFi owns all of them on a device it controls.
func TestRetiredControlKeysStillLoad(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte("controller:\n  host: 192.0.2.1\ndevices:\n  - name: s\n    driver: sonic\n    ssh: admin@192.0.2.40\n    control:\n      ports: all\n      address: true\n      igmp: true\n      ntp: false\n      syslog: true\n      hostname: false\n      reboot: true\n      ssh_keys: true\n      snmp: false\n"), 0o644)
	f, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if f.Devices[0].Control.Ports != "all" {
		t.Errorf("control = %+v", f.Devices[0].Control)
	}
}

// children: a port, a MAC (normalised) and a name (default: the MAC); a bad
// port, a bad MAC or two children on one port are config errors.
func TestChildren(t *testing.T) {
	load := func(children string) (*File, error) {
		p := filepath.Join(t.TempDir(), "c.yaml")
		os.WriteFile(p, []byte("controller:\n  host: 192.0.2.1\ndevices:\n  - name: s\n    driver: proxmox\n    ssh: root@node\n    children:\n"+children), 0o644)
		return Load(p)
	}
	f, err := load("      - {port: 54, mac: 02:00:00:00:00:AB, name: lanes}\n      - {port: 2, mac: 02-00-00-00-00-cd, report: mac}\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []Child{{Port: 54, MAC: "02:00:00:00:00:ab", Name: "lanes"}, {Port: 2, MAC: "02:00:00:00:00:cd", Name: "02:00:00:00:00:cd", Report: "mac"}}
	if got := f.Devices[0].Children; len(got) != 2 || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("children = %+v, want %+v", got, want)
	}
	for _, bad := range []string{
		"      - {port: 0, mac: 02:00:00:00:00:ab}\n",
		"      - {port: 3, mac: not-a-mac}\n",
		"      - {port: 3, mac: 02:00:00:00:00:00:00:01}\n",
		"      - {port: 3, mac: 02:00:00:00:00:ab}\n      - {port: 3, mac: 02:00:00:00:00:cd}\n",
		"      - {port: 3, mac: 02:00:00:00:00:ab, report: arp}\n",
	} {
		if _, err := load(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

func TestFanMode(t *testing.T) {
	for _, tc := range []struct {
		v  string
		ok bool
	}{{"", true}, {"quiet", true}, {"Default", true}, {"silent", false}} {
		dir := t.TempDir()
		p := filepath.Join(dir, "c.yaml")
		body := "controller:\n  host: 192.0.2.1\ndevices:\n  - name: sw\n    driver: sonic\n    ssh: admin@192.0.2.2\n    fan_mode: " + tc.v + "\n"
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := Load(p)
		if (err == nil) != tc.ok {
			t.Errorf("fan_mode %q: err %v, want ok=%v", tc.v, err, tc.ok)
			continue
		}
		if err == nil && f.Devices[0].FanMode != tc.v {
			t.Errorf("fan_mode %q loaded as %q", tc.v, f.Devices[0].FanMode)
		}
	}
}

// firmware: is the config file's -version: a version as a real device
// reports one, or the file is refused (docs/wire-shapes.md §5).
func TestFirmware(t *testing.T) {
	for _, tc := range []struct {
		v  string
		ok bool
	}{{"", true}, {"7.3.109.16640", true}, {"4.26.14", true}, {"4.26.14M", false}, {"v7.3.109", false}, {"202505.1238526-ff3c0c9f6", false}} {
		dir := t.TempDir()
		p := filepath.Join(dir, "c.yaml")
		body := "controller:\n  host: 192.0.2.1\ndevices:\n  - name: sw\n    driver: sonic\n    ssh: admin@192.0.2.2\n    firmware: \"" + tc.v + "\"\n"
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := Load(p)
		if (err == nil) != tc.ok {
			t.Errorf("firmware %q: err %v, want ok=%v", tc.v, err, tc.ok)
			continue
		}
		if err == nil && f.Devices[0].Firmware != tc.v {
			t.Errorf("firmware %q loaded as %q", tc.v, f.Devices[0].Firmware)
		}
	}
}

// lane_switches: auto (the default), manual or off, per device
// (docs/drivers/breakout.md 16).
func TestLaneSwitches(t *testing.T) {
	for _, tc := range []struct {
		v, want string
		ok      bool
	}{{"", "auto", true}, {"auto", "auto", true}, {"manual", "manual", true}, {"off", "off", true}, {"on", "", false}} {
		p := filepath.Join(t.TempDir(), "c.yaml")
		body := "controller:\n  host: 192.0.2.1\ndevices:\n  - name: sw\n    driver: sonic\n    ssh: admin@192.0.2.2\n    lane_switches: " + tc.v + "\n"
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := Load(p)
		if (err == nil) != tc.ok {
			t.Errorf("lane_switches %q: err %v, want ok=%v", tc.v, err, tc.ok)
			continue
		}
		if err == nil && f.Devices[0].LaneSwitches != tc.want {
			t.Errorf("lane_switches %q loaded as %q, want %q", tc.v, f.Devices[0].LaneSwitches, tc.want)
		}
	}
	if got := AutoLaneSwitchName("sw", 3); got != "sw-cage3" {
		t.Errorf("name %q", got)
	}
}

// A bridge on the device itself (options.transport: local) needs neither
// url: nor ssh:; any other entry still needs one (docs/drivers/
// proxmox-on-node.md §6).
func TestLocalTransportNeedsNoURLOrSSH(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "c.yaml")
	os.WriteFile(p, []byte("controller:\n  host: 192.0.2.1\ndevices:\n  - name: pve-1\n    driver: proxmox\n    ip: 192.0.2.11\n    options:\n      transport: local\n"), 0o644)
	f, err := Load(p)
	if err != nil {
		t.Fatalf("transport local without url or ssh: %v", err)
	}
	if !LocalTransport(f.Devices[0].Options) {
		t.Error("LocalTransport: false for transport local")
	}
	os.WriteFile(p, []byte("controller:\n  host: 192.0.2.1\ndevices:\n  - name: pve-1\n    driver: proxmox\n    ip: 192.0.2.11\n    options:\n      transport: ssh\n"), 0o644)
	if _, err := Load(p); err == nil || !strings.Contains(err.Error(), "url or ssh is required") {
		t.Errorf("transport ssh without ssh: %v", err)
	}
}

// A misspelled key is refused, wherever it is: control.port: off read as
// "unset" would have written every port.
func TestUnknownKeysAreRefused(t *testing.T) {
	load := func(body string) error {
		p := filepath.Join(t.TempDir(), "c.yaml")
		os.WriteFile(p, []byte(body), 0o644)
		_, err := Load(p)
		return err
	}
	const head = "controller:\n  host: 192.0.2.1\n"
	const dev = "devices:\n  - name: s\n    driver: sonic\n    ssh: admin@192.0.2.40\n"
	for name, tc := range map[string]struct{ body, key string }{
		"control": {head + dev + "    control:\n      port: \"off\"\n", "port"},
		"device":  {head + dev + "    contol:\n      ports: \"off\"\n", "contol"},
		"top":     {head + "statedir: /x\n" + dev, "statedir"},
	} {
		if err := load(tc.body); err == nil || !strings.Contains(err.Error(), "field "+tc.key+" not found") {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	// options: is the driver's own map and takes any key here.
	if err := load(head + dev + "    options:\n      anything: x\n"); err != nil {
		t.Errorf("options: %v", err)
	}
	if err := load(""); err == nil || !strings.Contains(err.Error(), "controller.host") {
		t.Errorf("empty file: %v", err)
	}
}
