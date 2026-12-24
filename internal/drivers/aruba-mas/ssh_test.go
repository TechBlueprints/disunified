package arubamas

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// switches runs an in-process stand-in for ArubaOS 7's shell: it prints a
// banner and the unprivileged prompt, asks for the password on `enable`,
// prints `show` command output, and closes the session on `drop`. It accepts
// password authentication only, as the real switch does.
type fakeSwitch struct {
	ln       net.Listener
	password string
	// closeAfter makes the server close the session once, after that many
	// commands, so the redial path is exercised.
	closeAfter   int
	mu           sync.Mutex
	commands     []string
	descriptions map[string]string
	saves        int
	enables      int
	knownHosts   string
}

func newFakeSwitch(t *testing.T, password string) *fakeSwitch {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if string(pass) != password {
				return nil, fmt.Errorf("bad password")
			}
			return nil, nil
		},
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSwitch{ln: ln, password: password, descriptions: map[string]string{}}
	// known_hosts for the client, in OpenSSH's format.
	kh := filepath.Join(t.TempDir(), "known_hosts")
	line := knownhosts.Line([]string{ln.Addr().String()}, signer.PublicKey())
	if err := os.WriteFile(kh, []byte(line+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.knownHosts = kh
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(t, c, cfg)
		}
	}()
	return f
}

func (f *fakeSwitch) serve(t *testing.T, c net.Conn, cfg *ssh.ServerConfig) {
	sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		return
	}
	defer sc.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		ch, reqs, err := nc.Accept()
		if err != nil {
			return
		}
		go func() {
			for req := range reqs {
				if req.Type == "pty-req" || req.Type == "shell" {
					req.Reply(true, nil)
				} else {
					req.Reply(false, nil)
				}
			}
		}()
		f.shell(t, ch)
		ch.Close()
	}
}

func (f *fakeSwitch) shell(t *testing.T, ch ssh.Channel) {
	write := func(s string) { ch.Write([]byte(s)) }
	write("\r\nArubaOS (MODEL: ArubaS2500-24P), Version 7.4.1.10\r\n\r\n")
	write("(switch) > ")
	enabled := false
	inConfig := false
	inIface := ""
	r := bufio.NewReader(ch)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimRight(line, "\r\n")
		f.mu.Lock()
		f.commands = append(f.commands, cmd)
		n := len(f.commands)
		f.mu.Unlock()
		if f.closeAfter > 0 && n > f.closeAfter {
			f.closeAfter = 0 // once: the redialled session may finish its poll
			return
		}
		switch {
		case cmd == "enable":
			f.mu.Lock()
			f.enables++
			f.mu.Unlock()
			if enabled {
				write("(switch) # ")
				continue
			}
			write("\r\nPassword: ")
			pw, err := r.ReadString('\n')
			if err != nil {
				return
			}
			if strings.TrimRight(pw, "\r\n") != f.password {
				write("\r\n% Invalid password\r\n")
				return
			}
			enabled = true
			write("\r\n(switch) # ")
		case cmd == "no paging":
			write("no paging\r\n(switch) # ")
		case strings.HasPrefix(cmd, "show version"):
			write("show version\r\nArubaOS (MODEL: ArubaS2500-24P), Version 7.4.1.10\r\nSwitch uptime is 1 day\r\n(switch) # ")
		case strings.HasPrefix(cmd, "show hostname"):
			write("show hostname\r\nHostname is switch\r\n(switch) # ")
		case cmd == "configure terminal":
			if !enabled {
				write("% Invalid input detected at '^' marker.\r\n(switch) > ")
				continue
			}
			inConfig = true
			write("configure terminal\r\nEnter Configuration commands, one per line. End with CNTL/Z\r\n(switch) (config) # ")
		case inConfig && strings.HasPrefix(cmd, "interface gigabitethernet "):
			iface := strings.Trim(cmd[len("interface gigabitethernet "):], `"`)
			inIface = iface
			write(`(switch) (gigabitethernet "` + iface + `") # `)
		case inIface != "" && strings.HasPrefix(cmd, "description "):
			f.mu.Lock()
			f.descriptions[inIface] = strings.Trim(cmd[len("description "):], `"`)
			f.mu.Unlock()
			write(`(switch) (gigabitethernet "` + inIface + `") # `)
		case inIface != "" && cmd == "exit":
			inIface = ""
			write("(switch) (config) # ")
		case inConfig && cmd == "exit":
			inConfig = false
			write("(switch) # ")
		case cmd == "write memory":
			f.mu.Lock()
			f.saves++
			f.mu.Unlock()
			write("write memory\r\nSaving Configuration...\r\n\r\nConfiguration Saved.\r\n(switch) # ")
		case cmd == "exit":
			return
		default:
			write(cmd + "\r\n% Invalid input detected at '^' marker.\r\n(switch) # ")
		}
	}
}

func dialFake(t *testing.T, f *fakeSwitch) *SSH {
	t.Helper()
	s, err := Dial(context.Background(), f.ln.Addr().String(), "admin", f.password, 5*time.Second, f.knownHosts)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	return s
}

func TestSSHRun(t *testing.T) {
	f := newFakeSwitch(t, "secret")
	s := dialFake(t, f)
	defer s.Close()
	if s.Logins != 1 {
		t.Errorf("Logins = %d, want 1 (enable password entered)", s.Logins)
	}
	out, err := s.Run(context.Background(), []string{"show version", "show hostname"})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out[0], "Version 7.4.1.10") || strings.Contains(out[0], "show version") {
		t.Errorf("show version output = %q", out[0])
	}
	if !strings.Contains(out[1], "Hostname is switch") {
		t.Errorf("show hostname output = %q", out[1])
	}
}

func TestSSHReusesSession(t *testing.T) {
	f := newFakeSwitch(t, "secret")
	s := dialFake(t, f)
	defer s.Close()
	for i := 0; i < 3; i++ {
		if _, err := s.Run(context.Background(), []string{"show version"}); err != nil {
			t.Fatalf("Run %d: %v", i, err)
		}
	}
	if s.Logins != 1 {
		t.Errorf("Logins = %d, want 1 (the session is reused)", s.Logins)
	}
}

func TestSSHRedialsDroppedSession(t *testing.T) {
	f := newFakeSwitch(t, "secret")
	s := dialFake(t, f)
	defer s.Close()
	f.mu.Lock()
	f.closeAfter = 1
	f.mu.Unlock()
	// The server closes after one command; the next poll redials and still
	// returns the first command's output.
	out, err := s.Run(context.Background(), []string{"show version"})
	if err != nil {
		t.Fatalf("Run after drop: %v", err)
	}
	if !strings.Contains(out[0], "7.4.1.10") {
		t.Errorf("output = %q", out[0])
	}
	if s.Logins != 2 {
		t.Errorf("Logins = %d, want 2 (one redial)", s.Logins)
	}
}

func TestSSHRefusal(t *testing.T) {
	f := newFakeSwitch(t, "secret")
	s := dialFake(t, f)
	defer s.Close()
	if _, err := s.Run(context.Background(), []string{"show nothing"}); err == nil {
		t.Fatal("Run accepted a command the switch refused")
	}
}

func TestSSHBadPassword(t *testing.T) {
	f := newFakeSwitch(t, "secret")
	if _, err := Dial(context.Background(), f.ln.Addr().String(), "admin", "wrong", 5*time.Second, f.knownHosts); err == nil {
		t.Fatal("Dial accepted a wrong password")
	}
}

func TestSSHUnpinnedHostKey(t *testing.T) {
	f := newFakeSwitch(t, "secret")
	// An empty known_hosts file means the host key is unknown, so the
	// handshake must fail rather than proceed unverified.
	kh := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(kh, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Dial(context.Background(), f.ln.Addr().String(), "admin", "secret", 5*time.Second, kh); err == nil {
		t.Fatal("Dial accepted an unknown host key")
	}
}

func TestStripEcho(t *testing.T) {
	raw := "show version\r\nArubaOS Version 7.4.1.10\r\n\r\n"
	if got := stripEcho(raw, "show version"); got != "ArubaOS Version 7.4.1.10" {
		t.Errorf("stripEcho = %q", got)
	}
}

func TestRefusal(t *testing.T) {
	for _, s := range []string{"% Invalid input detected at '^' marker.", "  Error: bad", "% Ambiguous command"} {
		if refusal(s) == "" {
			t.Errorf("refusal(%q) = empty", s)
		}
	}
	if refusal("Port  Name  Status\n1  x  connected") != "" {
		t.Error("refusal matched real output")
	}
}

func TestFixtureTransportNames(t *testing.T) {
	if got := fixtureName("show interface status"); got != "show-interface-status.txt" {
		t.Errorf("fixtureName = %q", got)
	}
	if got := fixtureName("show ip interface brief"); got != "show-ip-interface-brief.txt" {
		t.Errorf("fixtureName = %q", got)
	}
}

// SetDescription enters config mode, edits one interface and leaves exec
// mode as it found it, so the next poll's `show` commands still run.
func TestSSHSetDescription(t *testing.T) {
	f := newFakeSwitch(t, "secret")
	s := dialFake(t, f)
	defer s.Close()
	if err := s.SetDescription(context.Background(), "GE0/1/2", "drogon02.gravyflex.ca"); err != nil {
		t.Fatalf("SetDescription: %v", err)
	}
	f.mu.Lock()
	got := f.descriptions["0/1/2"]
	f.mu.Unlock()
	if got != "drogon02.gravyflex.ca" {
		t.Errorf("description = %q", got)
	}
	if err := s.SaveConfig(context.Background()); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	f.mu.Lock()
	saves := f.saves
	f.mu.Unlock()
	if saves != 1 {
		t.Errorf("saves = %d, want 1", saves)
	}
	// Back in exec mode: the poll's commands work.
	if _, err := s.Run(context.Background(), []string{"show version"}); err != nil {
		t.Fatalf("Run after a write: %v", err)
	}
}
