package sshrun

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// A test SSH server on 127.0.0.1 that accepts the listed keys and answers
// every exec with exit status 0 (startServer), or as exec says
// (startServerExec).
type testServer struct {
	addr      string
	knownHost string // a known_hosts file naming it
	attempts  atomic.Int32
}

func newKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func startServer(t *testing.T, accept ...ssh.PublicKey) *testServer {
	t.Helper()
	return startServerExec(t, nil, accept...)
}

func startServerExec(t *testing.T, exec func(net.Conn, ssh.Channel), accept ...ssh.PublicKey) *testServer {
	t.Helper()
	host := newKey(t)
	srv := &testServer{}
	cfg := &ssh.ServerConfig{PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
		for _, k := range accept {
			if string(k.Marshal()) == string(key.Marshal()) {
				return nil, nil
			}
		}
		return nil, errors.New("key not authorised")
	}}
	cfg.AddHostKey(host)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	srv.addr = l.Addr().String()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			srv.attempts.Add(1)
			go serve(c, cfg, exec)
		}
	}()
	srv.knownHost = filepath.Join(t.TempDir(), "known_hosts")
	line := knownhosts.Line([]string{knownhosts.Normalize(srv.addr)}, host.PublicKey())
	if err := os.WriteFile(srv.knownHost, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return srv
}

func serve(c net.Conn, cfg *ssh.ServerConfig, exec func(net.Conn, ssh.Channel)) {
	_, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		c.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, creqs, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			for r := range creqs {
				r.Reply(r.Type == "exec", nil)
				if r.Type == "exec" && exec != nil {
					exec(c, ch)
					continue
				}
				if r.Type == "exec" {
					io.Copy(io.Discard, ch)
					status := make([]byte, 4)
					binary.BigEndian.PutUint32(status, 0)
					ch.SendRequest("exit-status", false, status)
					ch.Close()
				}
			}
		}()
	}
}

// refusing is an agent key whose agent will not sign (1Password declining
// an identity: "agent: client error: EOF").
type refusing struct{ ssh.Signer }

func (refusing) Sign(io.Reader, []byte) (*ssh.Signature, error) {
	return nil, errors.New("agent: client error: EOF")
}

func fakeAgent(keys ...identity) func() ([]identity, error) {
	return func() ([]identity, error) { return keys, nil }
}

func writePub(t *testing.T, s ssh.Signer, comment string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "id.pub")
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(s.PublicKey()))) + " " + comment + "\n"
	if err := os.WriteFile(p, []byte(line), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// The live case: the agent's first key (the employer's) is accepted for
// the query but its signature fails; Go's client would give up on every
// later key in the same handshake. Each key now gets its own handshake.
func TestAgentKeysTriedOneAtATime(t *testing.T) {
	work, personal := newKey(t), newKey(t)
	srv := startServer(t, work.PublicKey(), personal.PublicKey())
	r := New(srv.addr, "admin")
	r.KnownHosts = srv.knownHost
	r.agentKeys = fakeAgent(identity{name: "work", signer: refusing{work}}, identity{name: "personal", signer: personal})
	var logged []string
	r.Logf = func(f string, a ...any) { logged = append(logged, f) }
	if _, err := r.Run(context.Background(), "true", ""); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r.Identity != "personal" || srv.attempts.Load() != 2 || len(logged) != 1 {
		t.Errorf("identity %q after %d handshakes, logged %v", r.Identity, srv.attempts.Load(), logged)
	}
}

// A .pub names the agent identity to use, and only that one is offered.
func TestPublicKeyFileSelectsTheAgentKey(t *testing.T) {
	work, personal := newKey(t), newKey(t)
	srv := startServer(t, work.PublicKey(), personal.PublicKey())
	r := New(srv.addr, "admin")
	r.KnownHosts = srv.knownHost
	r.KeyFile = writePub(t, personal, "personal@example.net")
	r.agentKeys = fakeAgent(identity{name: "work", signer: refusing{work}}, identity{name: "personal", signer: personal})
	if _, err := r.Run(context.Background(), "true", ""); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if r.Identity != "personal" || srv.attempts.Load() != 1 {
		t.Errorf("identity %q after %d handshakes; want the selected key, first try", r.Identity, srv.attempts.Load())
	}
}

func TestPublicKeyFileTheAgentLacks(t *testing.T) {
	work, personal := newKey(t), newKey(t)
	srv := startServer(t, personal.PublicKey())
	r := New(srv.addr, "admin")
	r.KnownHosts = srv.knownHost
	r.KeyFile = writePub(t, personal, "personal@example.net")
	r.agentKeys = fakeAgent(identity{name: "work", signer: work})
	_, err := r.Run(context.Background(), "true", "")
	if err == nil || !strings.Contains(err.Error(), "does not hold it") || !strings.Contains(err.Error(), "personal@example.net") {
		t.Errorf("Run = %v; want a clear 'the agent does not hold it'", err)
	}
	if srv.attempts.Load() != 0 {
		t.Error("nothing may be dialled for a key the agent lacks")
	}
}

// Every key refused: the error names each attempt.
func TestAllKeysRefused(t *testing.T) {
	a, b, other := newKey(t), newKey(t), newKey(t)
	srv := startServer(t, other.PublicKey())
	r := New(srv.addr, "admin")
	r.KnownHosts = srv.knownHost
	r.agentKeys = fakeAgent(identity{name: "key-a", signer: a}, identity{name: "key-b", signer: b})
	_, err := r.Run(context.Background(), "true", "")
	if err == nil || !strings.HasPrefix(err.Error(), "ssh handshake admin@") || !strings.Contains(err.Error(), "key-a:") || !strings.Contains(err.Error(), "key-b:") {
		t.Errorf("Run = %v", err)
	}
}

// A locked agent (SSH_AUTH_SOCK set, the agent erroring) is logged and the
// key files are tried after it; with no key file either, the agent's error
// is what the dial reports.
func TestAgentErrorFallsThroughToKeyFiles(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	home := t.TempDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".ssh", "id_ed25519"), pemEncode(block), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	srv := startServer(t, signer.PublicKey())
	r := New(srv.addr, "admin")
	r.KnownHosts = srv.knownHost
	var logged []string
	r.Logf = func(f string, a ...any) { logged = append(logged, fmt.Sprintf(f, a...)) }
	r.agentKeys = func() ([]identity, error) { return nil, errors.New("ssh agent: agent refused operation") }
	if _, err := r.Run(context.Background(), "true", ""); err != nil {
		t.Fatalf("Run with a locked agent and a key file = %v", err)
	}
	if !strings.Contains(strings.Join(logged, "\n"), "agent refused operation; trying the key files") {
		t.Errorf("the agent's error must be logged: %q", logged)
	}
	// No key file: the agent's error is the answer.
	if err := os.Remove(filepath.Join(home, ".ssh", "id_ed25519")); err != nil {
		t.Fatal(err)
	}
	r2 := New(srv.addr, "admin")
	r2.KnownHosts = srv.knownHost
	r2.agentKeys = r.agentKeys
	if _, err := r2.Run(context.Background(), "true", ""); err == nil || !strings.Contains(err.Error(), "agent refused operation") {
		t.Errorf("Run with a locked agent and no key file = %v", err)
	}
}

func pemEncode(b *pem.Block) []byte { return pem.EncodeToMemory(b) }

// A command that takes the host down (`sudo reboot` on SONiC) loses its
// session before it returns: the server drops the TCP connection, or just
// stops answering until the deadline. Both are SessionDropped; a command
// that exits non-zero and a host that cannot be dialled are not.
func TestSessionDropped(t *testing.T) {
	key := newKey(t)
	run := func(exec func(net.Conn, ssh.Channel), timeout time.Duration) error {
		srv := startServerExec(t, exec, key.PublicKey())
		r := New(srv.addr, "admin")
		r.KnownHosts = srv.knownHost
		r.agentKeys = fakeAgent(identity{name: "k", signer: key})
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		defer cancel()
		_, err := r.Run(ctx, "sudo reboot", "")
		return err
	}
	exit := func(code uint32) func(net.Conn, ssh.Channel) {
		return func(_ net.Conn, ch ssh.Channel) {
			status := make([]byte, 4)
			binary.BigEndian.PutUint32(status, code)
			ch.SendRequest("exit-status", false, status)
			ch.Close()
		}
	}
	for _, tc := range []struct {
		name    string
		exec    func(net.Conn, ssh.Channel)
		dropped bool
	}{
		{"connection closed", func(c net.Conn, _ ssh.Channel) { c.Close() }, true},
		{"channel closed without a status", func(_ net.Conn, ch ssh.Channel) { ch.Close() }, true},
		{"no answer until the deadline", func(net.Conn, ssh.Channel) {}, true},
		{"exit 0", exit(0), false},
		{"exit 1", exit(1), false},
	} {
		err := run(tc.exec, 500*time.Millisecond)
		t.Logf("%s: %v", tc.name, err)
		if got := SessionDropped(err); got != tc.dropped {
			t.Errorf("%s: SessionDropped(%v) = %v, want %v", tc.name, err, got, tc.dropped)
		}
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	r := New(addr, "admin")
	r.agentKeys = fakeAgent(identity{name: "k", signer: key})
	r.KnownHosts = filepath.Join(t.TempDir(), "known_hosts")
	os.WriteFile(r.KnownHosts, nil, 0o600)
	if _, err := r.Run(context.Background(), "sudo reboot", ""); err == nil || SessionDropped(err) {
		t.Errorf("a host that cannot be dialled: SessionDropped(%v) must be false", err)
	}
}

// A refusal printed to stdout -- SONiC's portconfig prints "fec fc is not in
// ['none', 'rs']" there and exits 1 with nothing on stderr, and the bridge
// logged "Process exited with status 1:" and no more (docs/drivers/sonic.md
// 11.8) -- is in the error after the stderr; a batch's stdout is cut to its
// tail, where the refusal is.
func TestRunErrorCarriesStdout(t *testing.T) {
	key := newKey(t)
	says := func(stdout, stderr string, code uint32) func(net.Conn, ssh.Channel) {
		return func(_ net.Conn, ch ssh.Channel) {
			io.WriteString(ch, stdout)
			io.WriteString(ch.Stderr(), stderr)
			status := make([]byte, 4)
			binary.BigEndian.PutUint32(status, code)
			ch.SendRequest("exit-status", false, status)
			ch.Close()
		}
	}
	run := func(exec func(net.Conn, ssh.Channel)) string {
		srv := startServerExec(t, exec, key.PublicKey())
		r := New(srv.addr, "admin")
		r.KnownHosts = srv.knownHost
		r.agentKeys = fakeAgent(identity{name: "k", signer: key})
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, err := r.Run(ctx, "bash -s", "set -e\nsudo config interface fec Ethernet8 fc\n")
		if err == nil {
			t.Fatal("no error for a non-zero exit")
		}
		return err.Error()
	}
	if got := run(says("fec fc is not in ['none', 'rs']\n", "", 1)); !strings.HasSuffix(got, "Process exited with status 1: stdout: fec fc is not in ['none', 'rs']") {
		t.Errorf("stdout only: %q", got)
	}
	if got := run(says(strings.Repeat("ok\n", 200)+"refused at the end", "Error: usage", 2)); !strings.Contains(got, "Error: usage | stdout: ...") || !strings.HasSuffix(got, "refused at the end") || len(got) > 420 {
		t.Errorf("both, long stdout: %q", got)
	}
	if got := run(says("", "", 1)); strings.Contains(got, "stdout") {
		t.Errorf("nothing said: %q", got)
	}
}

// silentPeer accepts TCP connections and never speaks.
func silentPeer(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { c.Close() })
		}
	}()
	return l.Addr().String()
}

// A host whose sshd accepts the connection and does not answer (part-way
// through a reboot, out of memory) holds Run no longer than its context or
// the runner's Timeout, and the command counts as never sent.
func TestHandshakeIsBounded(t *testing.T) {
	addr := silentPeer(t)
	run := func(ctx context.Context, timeout time.Duration) error {
		r := New(addr, "admin")
		r.Timeout = timeout
		r.agentKeys = fakeAgent(identity{name: "k", signer: newKey(t)})
		r.KnownHosts = filepath.Join(t.TempDir(), "known_hosts")
		os.WriteFile(r.KnownHosts, nil, 0o600)
		done := make(chan error, 1)
		go func() { _, err := r.Run(ctx, "sudo reboot", ""); done <- err }()
		select {
		case err := <-done:
			return err
		case <-time.After(10 * time.Second):
			t.Fatal("Run still blocked after 10 s")
			return nil
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if err := run(ctx, time.Minute); !errors.Is(err, context.DeadlineExceeded) || SessionDropped(err) {
		t.Errorf("context ended: %v (dropped %v)", err, SessionDropped(err))
	}
	if err := run(context.Background(), 200*time.Millisecond); err == nil || SessionDropped(err) {
		t.Errorf("Timeout ended: %v (dropped %v)", err, SessionDropped(err))
	}
}

// After a command that outlived its context the next Run dials afresh: the
// old connection may be dead, and nothing would say so for minutes.
func TestTimedOutCommandDropsTheConnection(t *testing.T) {
	key := newKey(t)
	var hang atomic.Bool
	hang.Store(true)
	srv := startServerExec(t, func(_ net.Conn, ch ssh.Channel) {
		if hang.Load() {
			return
		}
		ch.SendRequest("exit-status", false, make([]byte, 4))
		ch.Close()
	}, key.PublicKey())
	r := New(srv.addr, "admin")
	r.KnownHosts = srv.knownHost
	r.agentKeys = fakeAgent(identity{name: "k", signer: key})
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := r.Run(ctx, "sleep 60", ""); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	hang.Store(false)
	if _, err := r.Run(context.Background(), "true", ""); err != nil {
		t.Fatalf("next command: %v", err)
	}
	if n := srv.attempts.Load(); n != 2 {
		t.Errorf("%d connections, want 2", n)
	}
	r.Close()
}
