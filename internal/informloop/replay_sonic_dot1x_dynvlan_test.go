package informloop

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// The controller's 802.1X pushes on Network 11.0.104 (2026-12-01,
// controller-11.0.104/replies-stub-dot1x-dynvlan.ndjson; docs/drivers/
// sonic.md §11.26.15-16), captured from a stub USL8A that claimed 802.1X,
// replayed on the DX010's 802.1X capture (ports 1-8 take the stub's port
// keys): 802.1X off; on, with a RADIUS profile whose wired VLAN is on
// (dynvlan enabled), every port force-authorised; port 4 MAC Address, 5
// Credentials, 7 Multiple Credentials, 8 Always Unauthorized; the
// Unauthorized VLAN (guest_vlan 69); UniFi Integrated (dynvlan disabled);
// the Unauthorized VLAN again. The closed ports go to the hold VLAN alone
// with their VLANs handed to l2d, l2d hears dynvlan follow the push,
// guest_vlan is a note and never "unsupported", the secret reaches no log,
// and each reconcile after a push writes nothing.
func TestReplaySonicDX010Dot1XDynVLAN(t *testing.T) {
	var pushes []json.RawMessage
	for _, rec := range loadReplies(t, "controller-11.0.104/replies-stub-dot1x-dynvlan.ndjson") {
		var p struct {
			Type      string `json:"_type"`
			SystemCfg string `json:"system_cfg"`
		}
		if json.Unmarshal(rec.Payload, &p) == nil && p.Type == "setparam" && p.SystemCfg != "" {
			pushes = append(pushes, rec.Payload)
		}
	}
	if len(pushes) != 6 {
		t.Fatalf("%d pushes, want 6", len(pushes))
	}
	r, _ := newDot1XRig(t)
	r.l.collect(context.Background())
	r.l.reconcile(context.Background())
	r.writes()
	r.cycle("start")

	conf := func() map[string]any {
		var c map[string]any
		if err := json.Unmarshal([]byte(r.fr.L2Files["/etc/sonic/disunified/l2.json"]), &c); err != nil {
			t.Fatalf("l2.json: %v", err)
		}
		d, _ := c["dot1x"].(map[string]any)
		return d
	}
	push := func(i int) []string {
		t.Helper()
		r.sess.Apply(time.Now(), pushes[i])
		if !r.l.applyPending(context.Background()) {
			t.Fatalf("push %d was not consumed", i+1)
		}
		got := r.writes()
		r.cycle("push " + string(rune('1'+i)))
		return got
	}

	push(0)
	if d := conf(); d != nil {
		t.Errorf("push 1 (802.1X off): l2d has %v", d)
	}

	// On, dynvlan enabled, every port force-authorised: nothing is held.
	got := push(1)
	if j := strings.Join(got, "\n"); strings.Contains(j, "4093") || strings.Contains(j, "learn_mode drop") {
		t.Errorf("push 2: force-authorised ports were held:\n%s", j)
	}
	if d := conf(); d == nil || d["dynvlan"] != true || d["hold_vlan"] != float64(4093) {
		t.Errorf("push 2: l2d's section = %v", d)
	}

	// The four methods: ports 4, 5, 7 and 8 held, 1, 2, 3 and 6 not.
	got = push(2)
	for _, iface := range []string{"Ethernet12", "Ethernet16", "Ethernet24", "Ethernet28"} {
		if !containsInOrder(got, "sudo config vlan member add -u 4093 "+iface, "sudo sonic-db-cli CONFIG_DB hset 'PORT|"+iface+"' learn_mode drop") {
			t.Errorf("push 3: %s not held:\n%s", iface, strings.Join(got, "\n"))
		}
	}
	for _, iface := range []string{"Ethernet0", "Ethernet4", "Ethernet8", "Ethernet20"} {
		if strings.Contains(strings.Join(got, "\n"), "4093 "+iface) {
			t.Errorf("push 3: %s (force-authorised) was held", iface)
		}
	}
	d := conf()
	vlans, _ := d["vlans"].(map[string]any)
	if len(vlans) != 4 || d["ports"].(map[string]any)["Ethernet12"] != "mac_based" {
		t.Errorf("push 3: l2d's section = %v", d)
	}
	for iface, v := range vlans {
		if v.(map[string]any)["untagged"] != float64(4094) {
			t.Errorf("push 3: %s's VLANs for l2d = %v", iface, v)
		}
	}

	// The Unauthorized VLAN: a note, nothing written.
	if got := push(3); len(got) != 0 {
		t.Errorf("push 4 (guest_vlan) wrote %q", got)
	}
	// UniFi Integrated: dynvlan off, the gateway as the server.
	push(4)
	if d := conf(); d["dynvlan"] != nil || d["servers"].([]any)[0].(map[string]any)["ip"] != "192.0.2.1" {
		t.Errorf("push 5: l2d's section = %v", d)
	}
	push(5)

	s := r.log.String()
	if strings.Contains(s, "UNSUPPORTED") {
		t.Errorf("802.1X logged as unsupported:\n%s", s)
	}
	if strings.Count(s, "Unauthorized VLAN (VLAN 69) is not applied") != 1 {
		t.Errorf("the Unauthorized VLAN's note, once:\n%s", s)
	}
	if strings.Contains(s, "<secret>") {
		t.Errorf("the RADIUS secret reached the log")
	}
}
