package informloop

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/TechBlueprints/disunified/internal/device"
	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/jamesbraid/unifi-emu/inform"
)

// plainPacket is an inform packet whose header says it is not encrypted:
// what a host that holds no key can send.
func plainPacket(payload string) []byte {
	h := make([]byte, 0, 40)
	h = append(h, "TNBU"...)
	h = binary.BigEndian.AppendUint32(h, 1)
	h = append(h, 2, 0, 0, 0, 0, 2)
	h = binary.BigEndian.AppendUint16(h, 0)
	h = append(h, make([]byte, 16)...)
	h = binary.BigEndian.AppendUint32(h, 1)
	h = binary.BigEndian.AppendUint32(h, uint32(len(payload)))
	return append(h, payload...)
}

type keyRecorder struct{ keys []devicemodel.SSHKey }

func (k *keyRecorder) ApplyPorts(context.Context, []devicemodel.PortDesired) (int, error) {
	return 0, nil
}
func (k *keyRecorder) InstallSSHKeys(_ context.Context, ks []devicemodel.SSHKey) (int, error) {
	k.keys = append(k.keys, ks...)
	return len(ks), nil
}

// An adopted device obeys only replies sealed with its key.
func TestUnencryptedReplyIsRefused(t *testing.T) {
	const key = "0123456789abcdef0123456789abcdef"
	replies := []string{
		`{"_type":"setparam","mgmt_cfg":"cfgversion=aaaa\n","system_cfg":"sshd.auth.key.1.status=enabled\nsshd.auth.key.1.type=ssh-ed25519\nsshd.auth.key.1.value=QUFBQQ==\nsshd.auth.key.1.comment=key-1\n","cfgversion":"aaaa"}`,
		`{"_type":"cmd","cmd":"set-adopt","key":"00000000000000000000000000000003","uri":"http://192.0.2.66:8080/inform"}`,
	}
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = w.Write(plainPacket(replies[n]))
		n++
	}))
	defer srv.Close()
	desc := inform.Descriptor{MAC: "02:00:00:00:00:02", Model: "UDC48X6"}
	dir := t.TempDir()
	st := device.State{Adopted: true, Key: key, UseAESGCM: true, InformURL: srv.URL}
	sess := device.NewSession(desc, srv.URL, st, &device.Store{Path: filepath.Join(dir, "device.json")}, time.Now())
	drv := &keyRecorder{}
	var buf strings.Builder
	l, err := New(desc, sess, Config{Logger: log.New(&buf, "", 0), Controller: drv, ControlSSHKeys: true, RecordDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	l.informOnce(context.Background())
	l.informOnce(context.Background())
	if n != 2 {
		t.Fatalf("%d informs answered, want 2", n)
	}
	if len(drv.keys) > 0 {
		t.Errorf("an unencrypted reply installed an SSH key")
	}
	if sess.AuthKey() != key || sess.InformURL() != srv.URL {
		t.Errorf("an unencrypted reply replaced the key or the controller's address (%s)", sess.InformURL())
	}
	if !strings.Contains(buf.String(), "REFUSED") {
		t.Errorf("nothing logged:\n%s", buf.String())
	}
	b, err := os.ReadFile(filepath.Join(dir, "02:00:00:00:00:02.ndjson"))
	if err != nil {
		t.Fatal(err)
	}
	if key := "00000000000000000000000000000003"; strings.Contains(string(b), key) || strings.Contains(string(b), hex.EncodeToString([]byte(key))) {
		t.Errorf("the key of the refused set-adopt is in the reply log")
	}
}

func TestCheckSealed(t *testing.T) {
	packet := func(flags uint16) []byte {
		b := plainPacket("{}")
		binary.BigEndian.PutUint16(b[14:], flags)
		return b
	}
	for _, c := range []struct {
		flags        uint16
		adopted, gcm bool
		ok           bool
	}{
		{0x0009, true, true, true}, // the live controller's
		{0x0001, true, true, false},
		{0x0001, true, false, true},
		{0x0008, true, true, false},
		{0x0000, true, false, false},
		{0x0000, false, false, true}, // pending: the key is the public one
	} {
		if err := checkSealed(packet(c.flags), c.adopted, c.gcm); (err == nil) != c.ok {
			t.Errorf("flags %#04x adopted=%v gcm=%v: %v", c.flags, c.adopted, c.gcm, err)
		}
	}
}

// The outlet hold belongs to an adoption: after a Forget the next one's
// first push is held again.
func TestOutletHoldReturnsWithANewAdoption(t *testing.T) {
	oc := &planningOutlets{}
	l, sess, buf := newPendingOutletLoop(t, oc, false, "outlet.2.relay_state=enabled\n")
	l.applyPending(context.Background()) // changes nothing: ends the hold
	if !l.everOutletApplied {
		t.Fatal("setup: the hold did not end")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		enc, _ := (&inform.Packet{Payload: []byte(`{"_type":"setdefault"}`)}).Encode(sess.AuthKey())
		_, _ = w.Write(enc)
	}))
	defer srv.Close()
	sess.Apply(time.Now(), []byte(`{"_type":"cmd","cmd":"set-adopt","uri":"`+srv.URL+`"}`))
	l.informOnce(context.Background())
	if sess.Adopted() {
		t.Fatalf("not forgotten:\n%s", buf.String())
	}
	sess.Apply(time.Now(), []byte(`{"_type":"setparam","mgmt_cfg":"authkey=00000000000000000000000000000002\n"}`))
	sess.Apply(time.Now(), []byte(`{"_type":"setparam","mgmt_cfg":"cfgversion=n1\n","cfgversion":"n1","system_cfg":"outlet.2.relay_state=disabled\n"}`))
	before := len(oc.applied)
	l.applyPending(context.Background())
	if len(oc.applied) != before {
		t.Errorf("the new adoption's first outlet push was applied, not held:\n%s", buf.String())
	}
}

// A push that names no outlet does not end the hold.
func TestOutletHoldOutlastsAPushWithoutOutlets(t *testing.T) {
	oc := &planningOutlets{}
	l, sess, _ := newPendingOutletLoop(t, oc, false, "system.timezone=UTC0\n")
	l.applyPending(context.Background())
	sess.Apply(time.Now(), []byte(`{"_type":"setparam","mgmt_cfg":"cfgversion=n2\n","cfgversion":"n2","system_cfg":"outlet.2.relay_state=disabled\n"}`))
	before := len(oc.applied)
	l.applyPending(context.Background())
	if len(oc.applied) != before {
		t.Errorf("the first push naming outlets was applied, not held")
	}
}

type addressRecorder struct{ got []devicemodel.AddressDesired }

func (a *addressRecorder) ApplyAddress(_ context.Context, d devicemodel.AddressDesired) (bool, error) {
	a.got = append(a.got, d)
	return true, nil
}

// A move to DHCP still owed to the last adoption is not owed to the next,
// whose first push says DHCP by default.
func TestPendingDHCPEndsWithTheAdoption(t *testing.T) {
	desc := inform.Descriptor{MAC: "02:00:00:00:00:02", Model: "USPPDUP"}
	st := device.State{Adopted: true, Key: "0123456789abcdef0123456789abcdef", SystemCfg: "netconf.1.ip=0.0.0.0\n", DHCPPending: true, CfgVersion: "a"}
	sess := device.NewSession(desc, "http://192.0.2.1:8080/inform", st, nil, time.Now())
	sess.Apply(time.Now(), []byte(`{"_type":"setdefault"}`))
	sess.Apply(time.Now(), []byte(`{"_type":"setparam","mgmt_cfg":"authkey=00000000000000000000000000000002\n"}`))
	sess.Apply(time.Now(), []byte(`{"_type":"setparam","mgmt_cfg":"cfgversion=n1\n","cfgversion":"n1","system_cfg":"netconf.1.ip=0.0.0.0\ndhcpc.1.status=enabled\ndhcpc.1.devname=eth0\ndhcpc.status=enabled\n"}`))
	drv := &addressRecorder{}
	l, err := New(desc, sess, Config{Logger: log.New(io.Discard, "", 0), AddressController: drv})
	if err != nil {
		t.Fatal(err)
	}
	l.applyPending(context.Background())
	if len(drv.got) > 0 {
		t.Errorf("the new adoption's default DHCP was written to the device: %+v", drv.got)
	}
}

func TestAddressIntentTakesOnlyAddresses(t *testing.T) {
	push := func(ip, mask, gw, dns string) string {
		return "netconf.1.ip=" + ip + "\nnetconf.1.netmask=" + mask + "\nroute.1.gateway=" + gw + "\nroute.1.ip=0.0.0.0\nresolv.nameserver.1.ip=" + dns + "\n"
	}
	d, why, ok := addressIntent("", push("192.0.2.10", "255.255.255.0", "192.0.2.1", "192.0.2.53"))
	if !ok || d.PrefixLen != 24 || d.Gateway != "192.0.2.1" || len(d.DNS) != 1 {
		t.Fatalf("a good push: %+v %q %v", d, why, ok)
	}
	for _, bad := range [][3]string{
		{"192.0.2.10", "255.0.255.0", "192.0.2.1"},
		{"192.0.2.10", "255.255.255", "192.0.2.1"},
		{"192.0.2.10", "0.0.0.0", "192.0.2.1"},
		{"192.0.2.10; id", "255.255.255.0", "192.0.2.1"},
		{"192.0.2.10", "255.255.255.0", "192.0.2.1; id"},
	} {
		if d, why, ok := addressIntent("", push(bad[0], bad[1], bad[2], "192.0.2.53")); ok || why == "" {
			t.Errorf("%q taken: %+v (%q)", bad, d, why)
		}
	}
	if d, _, ok := addressIntent("", push("192.0.2.10", "255.255.255.0", "192.0.2.1", "$(id)")); !ok || len(d.DNS) != 0 {
		t.Errorf("a name server that is no address: %+v %v", d, ok)
	}
}

// A value that would break out of a device's command line is left out.
func TestOneWord(t *testing.T) {
	var out bytes.Buffer
	l := &Loop{cfg: Config{Logger: log.New(&out, "", 0)}}
	for range 2 {
		got := l.oneWord("NTP server", []string{"192.0.2.1", "192.0.2.2\nreload", "a b", `x"y`, "!z", "pool.example.net"})
		if !slices.Equal(got, []string{"192.0.2.1", "pool.example.net"}) {
			t.Errorf("got %q", got)
		}
	}
	if strings.Contains(out.String(), "reload") {
		t.Errorf("the value was logged: %s", &out)
	}
}
