package device

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"

	"github.com/TechBlueprints/disunified/internal/atomicfile"
)

// State is everything the controller gave the device that must survive a
// restart. Losing Key after adoption means the controller no longer
// recognises the device's informs and it has to be forgotten and re-adopted.
type State struct {
	Key        string `json:"authkey"`
	CfgVersion string `json:"cfgversion"`
	Adopted    bool   `json:"adopted"`
	UseAESGCM  bool   `json:"use_aes_gcm"`
	InformURL  string `json:"inform_url"`
	// ConfiguredURL is the inform URL the operator's configuration named when
	// InformURL was last taken from it (NewSession).
	ConfiguredURL string `json:"configured_url,omitempty"`

	Provisioned map[string]json.RawMessage `json:"provisioned,omitempty"` // setstate tables, echoed back

	// SystemCfg is the last system_cfg fully applied to the switch, and
	// CfgVersion above is its version. A push that has not been applied yet
	// waits in Pending*; the device keeps reporting the old CfgVersion until
	// it is, so the controller keeps re-sending rather than believing a lie.
	SystemCfg         string `json:"system_cfg,omitempty"`
	PendingCfgVersion string `json:"pending_cfgversion,omitempty"`
	PendingSystemCfg  string `json:"pending_system_cfg,omitempty"`

	// Firmware is the version the controller last "upgraded" the device to.
	// The controller cannot manage firmware on a bridged switch, so an
	// upgrade is accepted, the reboot emulated, and this version reported
	// from then on (persisted, so a restart does not look like a downgrade).
	// FirmwareBase is the switch's own version at that moment: when the
	// switch is really upgraded afterwards, the emulated version is dropped
	// and the truth is reported again.
	Firmware     string `json:"firmware,omitempty"`
	FirmwareBase string `json:"firmware_base,omitempty"`

	// BlockedSTA is the clients the controller blocks, from the last
	// setparam's blocked_sta (ParseBlockedSTA); BlockedSTAKnown says a
	// setparam has carried the field. Kept so that a restart does not let a
	// blocked client through until the controller's next setparam.
	BlockedSTA      []string `json:"blocked_sta,omitempty"`
	BlockedSTAKnown bool     `json:"blocked_sta_known,omitempty"`

	// DHCPPending says the controller's IP Settings went from static to
	// DHCP and the device has not taken the change yet (the write failed).
	// The push alone cannot say it: a chosen DHCP and the default DHCP are
	// the same keys. Kept so that the loop asks again, across a restart
	// too, until the write succeeds or a static setting replaces it.
	DHCPPending bool `json:"dhcp_pending,omitempty"`

	// AppliedLayout is the port layout the push in SystemCfg was last
	// applied or reconciled under: each port's identity (the loop's
	// portIdentities: interface name plus the interfaces behind it). At the
	// start the loop holds that push from every port whose identity has
	// changed since (a renumbering, a guest moved while stopped), until the
	// controller's next push (docs/drivers/breakout.md 16.20). Dropped with
	// the push; absent in a state file written before 2026-12-03.
	AppliedLayout map[int]string `json:"applied_layout,omitempty"`
}

func (st State) clone() State {
	c := st
	c.BlockedSTA = append([]string(nil), st.BlockedSTA...)
	c.AppliedLayout = maps.Clone(st.AppliedLayout)
	if st.Provisioned != nil {
		c.Provisioned = make(map[string]json.RawMessage, len(st.Provisioned))
		for k, v := range st.Provisioned {
			c.Provisioned[k] = v
		}
	}
	return c
}

func (st State) equal(o State) bool {
	if st.Key != o.Key || st.CfgVersion != o.CfgVersion || st.Adopted != o.Adopted ||
		st.UseAESGCM != o.UseAESGCM || st.InformURL != o.InformURL || len(st.Provisioned) != len(o.Provisioned) ||
		st.SystemCfg != o.SystemCfg || st.PendingCfgVersion != o.PendingCfgVersion || st.PendingSystemCfg != o.PendingSystemCfg ||
		st.Firmware != o.Firmware || st.FirmwareBase != o.FirmwareBase ||
		st.BlockedSTAKnown != o.BlockedSTAKnown || !equalStrings(st.BlockedSTA, o.BlockedSTA) ||
		st.DHCPPending != o.DHCPPending || st.ConfiguredURL != o.ConfiguredURL ||
		!maps.Equal(st.AppliedLayout, o.AppliedLayout) {
		return false
	}
	for k, v := range st.Provisioned {
		if !bytes.Equal(v, o.Provisioned[k]) {
			return false
		}
	}
	return true
}

// Store persists State as JSON at Path, mode 0600 (it holds the auth key).
type Store struct {
	Path string
}

// Load reads the state file. A missing file is a fresh device, not an error.
func (s *Store) Load() (State, error) {
	var st State
	b, err := os.ReadFile(s.Path)
	if errors.Is(err, os.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	if err := json.Unmarshal(b, &st); err != nil {
		return st, fmt.Errorf("state file %s does not parse, and it holds the adopted key: restore it from a backup, or remove it and forget and re-adopt the device in UniFi (the device stays down until then): %w", s.Path, err)
	}
	return st, nil
}

// Save writes atomically (temp file, sync, rename).
func (s *Store) Save(st State) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.Path), 0o755); err != nil {
		return err
	}
	return atomicfile.Write(s.Path, append(b, '\n'), 0o600)
}
