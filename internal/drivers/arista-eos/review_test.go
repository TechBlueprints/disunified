package aristaeos

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/crypto/ssh"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// hookTransport is the fixture transport with a say in each batch first.
type hookTransport struct {
	*FixtureTransport
	before func(cmds []string) error
}

func (h *hookTransport) Configure(ctx context.Context, cmds []string) error {
	if err := h.before(cmds); err != nil {
		h.mu.Lock()
		h.Configured = append(h.Configured, cmds)
		h.mu.Unlock()
		return err
	}
	return h.FixtureTransport.Configure(ctx, cmds)
}

func has(cmds []string, prefix string) bool {
	return slices.ContainsFunc(cmds, func(c string) bool { return strings.HasPrefix(c, prefix) })
}

// EOS 4.26 keeps one key per user, and the capture's "secondary" line is the
// dead one the driver used to leave there.
func TestSSHKeysFollowTheController(t *testing.T) {
	ctx := context.Background()
	c, ft := addressCollector(t, nil)
	c.SetSSHKeyUser("stu")
	if _, err := c.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if c.installedKey != "" {
		t.Errorf("the capture's secondary line was taken for a key: %q", c.installedKey)
	}
	a := devicemodel.SSHKey{Type: "ssh-ed25519", Value: "SCRUBBEDKEY1", Comment: "key 1"}
	b := devicemodel.SSHKey{Type: "ssh-ed25519", Value: "SCRUBBEDKEY2"}
	step := func(name string, keys []devicemodel.SSHKey, want string) {
		t.Helper()
		before := len(ft.Configured)
		if _, err := c.InstallSSHKeys(ctx, keys); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		var got []string
		for _, batch := range ft.Configured[before:] {
			for _, cmd := range batch {
				if strings.Contains(cmd, "username") {
					got = append(got, cmd)
				}
			}
		}
		if strings.Join(got, "|") != want {
			t.Errorf("%s: wrote %q, want %q", name, got, want)
		}
	}
	step("two keys", []devicemodel.SSHKey{a, b}, "username stu ssh-key ssh-ed25519 SCRUBBEDKEY1 key_1")
	step("again", []devicemodel.SSHKey{a, b}, "")
	step("another order", []devicemodel.SSHKey{b, a}, "")
	step("a withdrawn", []devicemodel.SSHKey{b}, "username stu ssh-key ssh-ed25519 SCRUBBEDKEY2")
	c.keyIsLogin = true
	step("none left, but the bridge logs in with it", nil, "")
	c.keyIsLogin = false
	step("none left", nil, "no username stu ssh-key")
	step("none left, again", nil, "")
	c.installedKey = "ssh-rsa SCRUBBEDKEY3 own"
	step("a key that was never the controller's", nil, "")
}

func TestSSHOptionsAreUsed(t *testing.T) {
	d, err := Driver{}.Open(context.Background(), devicemodel.DriverConfig{SSH: "admin@192.0.2.1:2222",
		Options: map[string]string{"ssh_key": "/k/id", "known_hosts": "/k/hosts"}})
	if err != nil {
		t.Fatal(err)
	}
	c := d.(*Collector)
	for _, tr := range []Transport{c.t, c.redial("192.0.2.9")} {
		s := tr.(*SSH)
		if s.KeyFile != "/k/id" || s.KnownHosts != "/k/hosts" || !strings.HasSuffix(s.Addr, ":2222") {
			t.Errorf("transport = %+v", s.SSH)
		}
	}
	if c.host != "192.0.2.1" || !c.keyIsLogin {
		t.Errorf("host %q, keyIsLogin %v", c.host, c.keyIsLogin)
	}
}

// A switch that takes the connection and then says nothing costs a collect its
// time limit, not the bridge.
func TestASilentSwitchDoesNotHangTheCollect(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	t.Setenv("SSH_AUTH_SOCK", "")
	dir := t.TempDir()
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	blk, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	s := NewSSH(ln.Addr().String(), "admin")
	s.KnownHosts, s.KeyFile = filepath.Join(dir, "known_hosts"), filepath.Join(dir, "id")
	if err := errors.Join(os.WriteFile(s.KnownHosts, nil, 0o600), os.WriteFile(s.KeyFile, pem.EncodeToMemory(blk), 0o600)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := NewCollector(s).Start(ctx); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a switch that never answered was read")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the collect outlived its context")
	}
}

// Nothing is saved while a change the switch may take back is running.
func TestNoWriteMemoryWhileACommitIsUnconfirmed(t *testing.T) {
	ctx := context.Background()
	silent := func(string) Transport {
		return &failingTransport{}
	}
	c, ft := addressCollector(t, silent)
	if _, err := c.ApplyAddress(ctx, devicemodel.AddressDesired{IP: "192.0.2.9", PrefixLen: 16, Gateway: "192.0.2.2"}); err == nil {
		t.Fatal("a move nobody confirmed was reported as done")
	}
	before := len(ft.Configured)
	if _, err := c.EnsureVLANs(ctx, []int{3999}); err == nil {
		t.Error("a batch ending in write memory went out")
	}
	if len(ft.Configured) != before {
		t.Errorf("written: %v", ft.Configured[before:])
	}
	c.unconfirmed = time.Now().Add(-time.Second)
	if n, err := c.EnsureVLANs(ctx, []int{3999}); err != nil || n != 1 {
		t.Errorf("after the timer: %d, %v", n, err)
	}
}

type failingTransport struct{}

func (*failingTransport) Run(context.Context, []string) ([]json.RawMessage, error) {
	return nil, errors.New("connection refused")
}
func (*failingTransport) Configure(context.Context, []string) error {
	return errors.New("connection refused")
}
func (*failingTransport) Close() error { return nil }

// The answer to an address change goes to the address that just went away: the
// driver dials the new one and confirms there.
func TestAddressChangeIsConfirmedWhenItsAnswerIsLost(t *testing.T) {
	var ft *FixtureTransport
	c, ft := addressCollector(t, nil)
	c.redial = func(string) Transport { return ft }
	c.t = &hookTransport{ft, func(cmds []string) error {
		if has(cmds, "commit timer") {
			return errors.New("eAPI POST: context deadline exceeded")
		}
		return nil
	}}
	changed, err := c.ApplyAddress(context.Background(), devicemodel.AddressDesired{IP: "192.0.2.9", PrefixLen: 16, Gateway: "192.0.2.2"})
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	last := ft.Configured[len(ft.Configured)-1]
	if !strings.HasSuffix(last[1], " commit") || c.host != "192.0.2.9" || !c.unconfirmed.IsZero() {
		t.Errorf("last batch %v, host %s, unconfirmed %v", last, c.host, c.unconfirmed)
	}
}

// One EOS refuses leaves no session open (it holds five).
func TestARefusedAddressChangeAbortsItsSession(t *testing.T) {
	c, ft := addressCollector(t, nil)
	c.t = &hookTransport{ft, func(cmds []string) error {
		if has(cmds, "commit timer") {
			return &rpcError{Code: 1002, Message: "CLI command 4 of 6 failed"}
		}
		return nil
	}}
	if _, err := c.ApplyAddress(context.Background(), devicemodel.AddressDesired{IP: "192.0.2.9", PrefixLen: 16}); err == nil {
		t.Fatal("a refused change was reported as done")
	}
	if last := ft.Configured[len(ft.Configured)-1]; !strings.HasSuffix(last[1], " abort") || !c.unconfirmed.IsZero() {
		t.Errorf("last batch %v, unconfirmed %v", last, c.unconfirmed)
	}
}

// A mirror somebody made by hand is removed under its own number.
func TestMirrorIsRemovedUnderItsOwnNumber(t *testing.T) {
	ports := []devicemodel.Port{{Index: 1, IfName: "Ethernet1"}, {Index: 5, IfName: "Ethernet5"}}
	key := func(name string) (int, int, bool) { return parseEthName(name) }
	rc := showRunningConfig{Cmds: map[string]*configSection{
		"monitor session 2 source Ethernet1 both":    nil,
		"monitor session 2 destination Ethernet5":    nil,
		"monitor session 5 destination Ethernet1009": nil,
	}}
	var sys devicemodel.System
	have := applyRunningConfig(ports, &sys, rc, key, ownSession)
	if ports[1].MirrorFrom != 1 || have[5] != 2 {
		t.Fatalf("read: mirror from %d, sessions %v", ports[1].MirrorFrom, have)
	}
	got := mirrorCommands(ports, []devicemodel.PortDesired{{Index: 5}}, 0, have, nil, func(string, ...any) {})
	if len(got) != 1 || got[0] != "no monitor session 2" {
		t.Errorf("commands = %v", got)
	}
}

// A switch-wide setting EOS refuses does not keep the guard from being written.
func TestARefusedSettingDoesNotStopTheRules(t *testing.T) {
	c, ft := aclCollector(t, nil)
	c.last = withAccess(c.last, 1, "Ethernet2")
	c.t = &hookTransport{ft, func(cmds []string) error {
		if has(cmds, "ntp server") {
			return &rpcError{Code: 1002, Message: "CLI command failed"}
		}
		return nil
	}}
	on := true
	_, err := c.ApplyDevice(context.Background(), devicemodel.DeviceDesired{ManageNTP: true, NTPServers: []string{"192.0.2.77"},
		DHCPSnooping: &on, DHCPGuards: capturedSnoopGuards[:1]})
	if err == nil {
		t.Error("the refused setting was not reported")
	}
	if !slices.ContainsFunc(ft.Configured, func(b []string) bool { return has(b, "ip access-list") }) {
		t.Errorf("no access list was written: %v", ft.Configured)
	}
}

// A long description is cut between characters, and what the switch then
// reports is not a change.
func TestALongDescriptionIsCutBetweenCharacters(t *testing.T) {
	out := sanitizeDescription(strings.Repeat("a", 239) + "éé")
	if !utf8.ValidString(out) || len(out) != 239 || sanitizeDescription(out) != out {
		t.Errorf("%d bytes, valid %v", len(out), utf8.ValidString(out))
	}
}

func TestAnIPv6SyslogHostSettles(t *testing.T) {
	if got := listDiff("logging host ", []string{"2001:db8::5", "[2001:db8::6]:1514"}, []string{"2001:db8::5", "[2001:db8::6]:1514"}); len(got) != 0 {
		t.Errorf("nothing changed, wrote %v", got)
	}
	if got := listDiff("logging host ", nil, []string{"[2001:db8::6]:1514"}); !slices.Equal(got, []string{"logging host 2001:db8::6 1514"}) {
		t.Errorf("wrote %v", got)
	}
}
