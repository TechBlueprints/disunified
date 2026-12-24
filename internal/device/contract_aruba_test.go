package device

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
	arubamas "github.com/TechBlueprints/disunified/internal/drivers/aruba-mas"
)

// The Aruba MAS driver's payload, built by the real driver from real CLI
// captures (docs/fixtures/aruba-mas-7.4.1), must meet the same contract as a
// real UniFi switch inform. What an S2500 on ArubaOS 7.4 cannot report is
// listed with the reason.
var arubaContractOmissions = map[string]string{
	"fan_table":            "the switch reports fan RPM only, never the speed percentage the controller's fan model takes, so no fan is claimed",
	"fan_level":            "as fan_table: no speed percentage to summarise",
	"mac_table_capability": "ArubaOS 7 never states the MAC table's capacity",
}

// arubaUplinkOmissions: the uplink this switch is configured with is the
// copper port facing the gateway, so the references' optical identity keys
// have nothing to describe. The optic keys are exercised on the down cage.
var arubaUplinkOmissions = map[string]string{
	"fec":            "the S2500 runs no forward error correction",
	"sfp_found":      "the uplink is a copper 1000Base-T port, not a cage",
	"sfp_vendor":     "copper uplink: no optic identity",
	"sfp_part":       "copper uplink: no optic identity",
	"sfp_serial":     "copper uplink: no optic identity",
	"sfp_compliance": "copper uplink: no optic identity",
	"sfp_rev":        "copper uplink: no optic identity",
}

// arubaDownPortOmissions: the one down cage (GE0/1/3) has no module seated,
// and ArubaOS 7 sends no optic alarm bits for a cage it sees nothing in.
var arubaDownPortOmissions = map[string]string{
	"fec":         "the S2500 runs no forward error correction",
	"sfp_rxfault": "the empty cage sends no optic alarm bits; they travel only with a module seated",
	"sfp_txfault": "as sfp_rxfault",
}

func runContractAruba(t *testing.T, ours map[string]any) {
	t.Helper()
	merge := func(ms ...map[string]string) map[string]string {
		out := map[string]string{}
		for _, m := range ms {
			for k, v := range m {
				out[k] = v
			}
		}
		return out
	}
	omit := merge(contractOmissions, switchOmissions, arubaContractOmissions)
	portOmit := merge(portOmissions, arubaDownPortOmissions)
	upOmit := merge(portOmit, arubaUplinkOmissions)
	for _, ref := range contractReferences {
		real := loadFixtureJSON(t, ref.path)
		compareKeys(t, "aruba-mas "+ref.path+" device", real, ours, omit)
		compareKeys(t, "aruba-mas "+ref.path+" uplink port", uplinkPort(t, real), uplinkPort(t, ours), mergeOmissions(upOmit, ref.uplinkOmit))
		rd := downPort(t, real, false)
		_, optical := rd["sfp_found"]
		compareKeys(t, "aruba-mas "+ref.path+" down port", rd, downPort(t, ours, optical), portOmit)
	}
	if u, ok := ours["uplink"].(string); !ok || u == "" {
		t.Errorf("aruba-mas: uplink must be the management interface name (a string), got %v", ours["uplink"])
	}
	checkSerial(t, "aruba-mas", ours)
}

func buildArubaContractPayload(t *testing.T) map[string]any {
	t.Helper()
	// The uplink is pinned to the copper port facing the gateway (index 5),
	// as the site configures it: the gateway sends no LLDP, so the fallback
	// would name a hypervisor instead.
	dev := arubamas.FixtureDevice(filepath.Join("..", "..", "docs", "fixtures", "aruba-mas-7.4.1"))
	snap, err := dev.Start(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ip := snap.System.Addresses[0].IP
	desc, err := DescriptorFor("USWED72", snap, Identity{MAC: snap.System.MAC, IP: ip, Hostname: snap.System.Hostname, UDAPIVersion: "1.0.0", UplinkPort: 5})
	if err != nil {
		t.Fatal(err)
	}
	// Read-only: the device is configured with control.ports: off, so the
	// driver claims no capabilities and the controller offers no settings.
	desc.FWCaps = FWCapsFor(devicemodel.Capabilities{})
	st := State{Key: "0123456789abcdef0123456789abcdef", Adopted: true, UseAESGCM: true, CfgVersion: "abc"}
	sess := NewSession(desc, "http://192.0.2.1:8080/inform", st, nil, time.Now())
	sess.SetSnapshot(snap)
	sess.SetGatewayIP("192.0.2.1")
	var m map[string]any
	if err := json.Unmarshal(sess.BuildPayload(time.Now()), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestWireContractAruba(t *testing.T) {
	ours := buildArubaContractPayload(t)
	runContractAruba(t, ours)

	if mac, _ := ours["mac"].(string); mac != "02:00:00:02:00:00" {
		t.Errorf("the device MAC must be the switch's HW MAC base, got %s", mac)
	}
	ports, _ := ours["port_table"].([]any)
	if len(ports) != 28 {
		t.Errorf("port_table has %d ports, want 28", len(ports))
	}
	if caps, _ := ours["caps"].(float64); caps != 0 {
		t.Errorf("caps = %v, want 0 (control.ports: off)", caps)
	}
}
