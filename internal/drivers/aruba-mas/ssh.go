package arubamas

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
)

// prompt matches ArubaOS' shell prompt: `(hostname) >` unprivileged and
// `(hostname) #` in enable mode.
var prompt = regexp.MustCompile(`\([^)\r\n]{1,64}\)\s*[>#]`)

// SSH is the CLI transport for ArubaOS 7: password authentication, one pty
// shell, commands typed at the prompt. That build offers no exec channel and
// no modern algorithms — aes*-ctr/cbc, group14, an ssh-rsa host key — and it
// prints a `(hostname) #` prompt instead of framing each command's output, so
// the session is driven by matching the prompt.
//
// The session stays open across polls and is redialled when it drops; the
// hostname in the prompt is the only thing that changes, and the pattern is
// deliberately loose about it.
type SSH struct {
	Addr     string // host:port
	User     string
	Password string
	Timeout  time.Duration
	// KnownHosts verifies the switch's key; "" means ~/.ssh/known_hosts.
	KnownHosts string
	// Logins counts the sessions dialled (tests assert the reuse).
	Logins int

	mu      sync.Mutex
	client  *ssh.Client
	session *ssh.Session
	stdin   io.WriteCloser
	out     *promptReader
}

// Dial opens the session, enters enable mode and turns paging off.
func Dial(ctx context.Context, addr, user, password string, timeout time.Duration, knownHostsFile string) (*SSH, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	kh := knownHostsFile
	if kh == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("aruba-mas: no home directory to find known_hosts in: %w", err)
		}
		kh = filepath.Join(home, ".ssh", "known_hosts")
	}
	t := &SSH{Addr: addr, User: user, Password: password, Timeout: timeout, KnownHosts: kh}
	if err := t.connect(ctx); err != nil {
		return nil, err
	}
	return t, nil
}

func (t *SSH) clientConfig() (*ssh.ClientConfig, error) {
	cb, err := knownhosts.New(t.KnownHosts)
	if err != nil {
		return nil, fmt.Errorf("aruba-mas: known_hosts %s: %w (add the switch with ssh-keyscan -t rsa %s)", t.KnownHosts, err, t.Addr)
	}
	return &ssh.ClientConfig{
		User:            t.User,
		Auth:            []ssh.AuthMethod{ssh.Password(t.Password)},
		HostKeyCallback: cb,
		Timeout:         t.Timeout,
		// ArubaOS 7.4 predates RFC 8332 and SHA-2; x/crypto/ssh keeps those
		// algorithms behind its "insecure" names, which must be listed.
		Config: ssh.Config{
			KeyExchanges: []string{
				ssh.KeyExchangeDH14SHA256, ssh.InsecureKeyExchangeDH14SHA1,
			},
			// aes256-cbc is offered by the switch and not implemented by
			// x/crypto/ssh, so the CBC choice that can be made is aes128-cbc.
			Ciphers: []string{
				ssh.CipherAES128CTR, ssh.CipherAES256CTR, ssh.InsecureCipherAES128CBC,
			},
			MACs: []string{ssh.HMACSHA1, ssh.HMACSHA256},
		},
		HostKeyAlgorithms: []string{ssh.KeyAlgoRSASHA256, ssh.KeyAlgoRSA},
	}, nil
}

func (t *SSH) connect(ctx context.Context) error {
	cfg, err := t.clientConfig()
	if err != nil {
		return err
	}
	d := net.Dialer{Timeout: t.Timeout}
	conn, err := d.DialContext(ctx, "tcp", t.Addr)
	if err != nil {
		return fmt.Errorf("aruba-mas: ssh dial %s: %w", t.Addr, err)
	}
	cc, chans, reqs, err := ssh.NewClientConn(conn, t.Addr, cfg)
	if err != nil {
		conn.Close()
		return fmt.Errorf("aruba-mas: ssh handshake %s@%s: %w", t.User, t.Addr, err)
	}
	t.client = ssh.NewClient(cc, chans, reqs)
	sess, err := t.client.NewSession()
	if err != nil {
		t.client.Close()
		t.client = nil
		return fmt.Errorf("aruba-mas: ssh session: %w", err)
	}
	// The CLI prints nothing without a pty, and ArubaOS refuses `terminal
	// width`, so the width here is the only control over wrapping.
	if err := sess.RequestPty("vt100", 512, 200, ssh.TerminalModes{}); err != nil {
		sess.Close()
		t.client.Close()
		t.client = nil
		return fmt.Errorf("aruba-mas: pty: %w", err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		sess.Close()
		t.client.Close()
		t.client = nil
		return fmt.Errorf("aruba-mas: stdin: %w", err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		sess.Close()
		t.client.Close()
		t.client = nil
		return fmt.Errorf("aruba-mas: stdout: %w", err)
	}
	sess.Stderr = sess.Stdout
	if err := sess.Shell(); err != nil {
		sess.Close()
		t.client.Close()
		t.client = nil
		return fmt.Errorf("aruba-mas: shell: %w", err)
	}
	t.session = sess
	t.stdin = stdin
	t.out = newPromptReader(stdout)
	t.Logins++

	// The login banner ends at the first prompt.
	if _, _, err := t.out.read(ctx, t.Timeout); err != nil {
		t.drop()
		return fmt.Errorf("aruba-mas: login banner: %w", err)
	}
	// The unprivileged shell asks for the password to enter enable mode; the
	// same one lets it through. A switch that already opens privileged
	// answers with a prompt instead, so this is sent only when asked.
	if err := t.send("enable\n"); err != nil {
		t.drop()
		return err
	}
	_, marker, err := t.out.read(ctx, t.Timeout, "Password:")
	if err != nil {
		t.drop()
		return fmt.Errorf("aruba-mas: enable: %w", err)
	}
	if marker != "" {
		if err := t.send(t.Password + "\n"); err != nil {
			t.drop()
			return fmt.Errorf("aruba-mas: enable password: %w", err)
		}
		if _, _, err := t.out.read(ctx, t.Timeout); err != nil {
			t.drop()
			return fmt.Errorf("aruba-mas: enable password (is the login user allowed to enable?): %w", err)
		}
	}
	// Otherwise a long table is printed a page at a time. This is a display
	// setting only; ArubaOS 7 accepts `no paging` and refuses `terminal width`.
	if _, err := t.command(ctx, "no paging"); err != nil {
		t.drop()
		return fmt.Errorf("aruba-mas: no paging: %w", err)
	}
	return nil
}

// send writes one command line to the shell.
func (t *SSH) send(s string) error {
	_, err := io.WriteString(t.stdin, s)
	return err
}

// command sends a command and returns its output with the echoed line
// removed.
func (t *SSH) command(ctx context.Context, c string) (string, error) {
	if err := t.send(c + "\n"); err != nil {
		return "", fmt.Errorf("aruba-mas: send %q: %w", c, err)
	}
	raw, _, err := t.out.read(ctx, t.Timeout)
	if err != nil {
		return "", fmt.Errorf("aruba-mas: %q: %w", c, err)
	}
	if bad := refusal(raw); bad != "" {
		return "", fmt.Errorf("aruba-mas: %q refused: %s", c, bad)
	}
	return stripEcho(raw, c), nil
}

// Run implements Transport: every command in one session, in order.
func (t *SSH) Run(ctx context.Context, cmds []string) ([]string, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	retried := false
	if t.session == nil {
		if err := t.connect(ctx); err != nil {
			return nil, err
		}
	}
	out := make([]string, 0, len(cmds))
	for i, c := range cmds {
		body, err := t.command(ctx, c)
		if err != nil {
			// A session the switch closed between polls is redialled once,
			// before any command has returned, so a poll that starts on a
			// dead connection still completes.
			if i == 0 && !retried && ctx.Err() == nil {
				retried = true
				t.drop()
				if err2 := t.connect(ctx); err2 == nil {
					body, err = t.command(ctx, c)
				}
			}
			if err != nil {
				return nil, err
			}
		}
		out = append(out, body)
	}
	return out, nil
}

// refusal reports the line ArubaOS prints for a command it does not have or
// does not accept.
func refusal(out string) string {
	for _, line := range strings.Split(out, "\n") {
		switch t := strings.TrimSpace(line); {
		case strings.HasPrefix(t, "% Invalid input"),
			strings.HasPrefix(t, "% Ambiguous"),
			strings.HasPrefix(t, "% Incomplete"),
			strings.HasPrefix(t, "Invalid input"),
			strings.HasPrefix(t, "Error:"):
			return t
		}
	}
	return ""
}

// stripEcho drops the command line the shell echoed and the blank lines after
// it, leaving the output.
func stripEcho(raw, cmd string) string {
	lines := strings.Split(normalise(raw), "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) == cmd {
			lines = lines[i+1:]
			break
		}
	}
	for len(lines) > 0 && strings.TrimSpace(lines[0]) == "" {
		lines = lines[1:]
	}
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	return strings.Join(lines, "\n")
}

func normalise(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "\r\n", "\n"), "\r", "\n")
}

// Close ends the session.
func (t *SSH) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.drop()
}

func (t *SSH) drop() error {
	var err error
	if t.session != nil {
		err = t.session.Close()
		t.session = nil
	}
	if t.client != nil {
		t.client.Close()
		t.client = nil
	}
	if t.out != nil {
		t.out.stop()
		t.out = nil
	}
	t.stdin = nil
	return err
}

// promptReader reads the shell's output. One goroutine owns the pipe for the
// session's life and hands chunks over a channel, so a read that times out
// leaves no second reader behind on the same pipe; bytes that arrive after a
// stop point are kept for the next read.
type promptReader struct {
	chunks chan []byte
	buf    []byte
	once   sync.Once
	done   chan struct{}
}

func newPromptReader(r io.Reader) *promptReader {
	p := &promptReader{chunks: make(chan []byte), done: make(chan struct{})}
	go func() {
		defer close(p.chunks)
		b := make([]byte, 4096)
		for {
			n, err := r.Read(b)
			if n > 0 {
				chunk := make([]byte, n)
				copy(chunk, b[:n])
				select {
				case p.chunks <- chunk:
				case <-p.done:
					return
				}
			}
			if err != nil {
				return
			}
		}
	}()
	return p
}

func (p *promptReader) stop() { p.once.Do(func() { close(p.done) }) }

// read returns everything before the next stop point, and which stop point
// it was: "" for the shell prompt, otherwise the marker matched. Markers let
// a caller stop on something that is not a prompt, such as `enable`'s
// password question.
func (p *promptReader) read(ctx context.Context, timeout time.Duration, markers ...string) (body, marker string, err error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		promptStart, promptEnd, havePrompt := p.findPrompt()
		for _, m := range markers {
			idx := bytes.Index(p.buf, []byte(m))
			if idx < 0 || (havePrompt && promptStart < idx) {
				continue
			}
			stop := idx + len(m)
			out := string(p.buf[:stop])
			p.buf = append(p.buf[:0], p.buf[stop:]...)
			return out, m, nil
		}
		if havePrompt {
			out := string(p.buf[:promptStart])
			p.buf = append(p.buf[:0], p.buf[promptEnd:]...)
			return out, "", nil
		}
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-timer.C:
			return "", "", errors.New("aruba-mas: no prompt within the read deadline")
		case chunk, ok := <-p.chunks:
			if !ok {
				return "", "", io.EOF
			}
			p.buf = append(p.buf, chunk...)
			// ArubaOS pages with a `--More--` prompt when paging is on (a
			// fresh session after a drop); a space continues it.
			if bytes.Contains(p.buf, []byte("--More--")) {
				p.buf = bytes.ReplaceAll(p.buf, []byte("--More--"), nil)
			}
		}
	}
}

// findPrompt locates a prompt and returns the body length before it and the
// offset just past it. A prompt counts only at the end of a line, because the
// echoed command and table cells can contain the same characters.
func (p *promptReader) findPrompt() (int, int, bool) {
	locs := prompt.FindAllIndex(p.buf, -1)
	for i := len(locs) - 1; i >= 0; i-- {
		start, end := locs[i][0], locs[i][1]
		rest := bytes.TrimRight(p.buf[end:], " \t")
		if len(rest) > 0 && !bytes.HasPrefix(rest, []byte("\n")) && !bytes.HasPrefix(rest, []byte("\r")) {
			continue
		}
		return start, end, true
	}
	return 0, 0, false
}

// SetDescription writes one interface's description. The write is the
// switch's own configuration command, so it runs in config mode, one
// interface at a time:
//
//	configure terminal
//	interface gigabitethernet "0/1/2"
//	description "drogon02.gravyflex.ca"
//	exit
//	exit
//
// ArubaOS applies the description at once but keeps it only after
// `write memory` (SaveConfig); until then a reload drops it.
func (t *SSH) SetDescription(ctx context.Context, ifName, desc string) error {
	slot, ok := configSlot(ifName)
	if !ok {
		return fmt.Errorf("aruba-mas: %q is not a front-panel interface", ifName)
	}
	if strings.ContainsAny(desc, "\"\r\n") {
		return fmt.Errorf("aruba-mas: description %q has a quote or newline", desc)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.session == nil {
		if err := t.connect(ctx); err != nil {
			return err
		}
	}
	stmts := []string{
		"configure terminal",
		"interface gigabitethernet " + slot,
		`description "` + desc + `"`,
		"exit",
		"exit",
	}
	for _, s := range stmts {
		if _, err := t.command(ctx, s); err != nil {
			// Where the edit stopped is unknown — the pty may be in config
			// mode, an interface sub-mode, or gone. Drop the session: the
			// next poll dials a fresh one in exec mode.
			t.drop()
			return err
		}
	}
	return nil
}

// SaveConfig writes the running configuration to the startup configuration.
func (t *SSH) SaveConfig(ctx context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.session == nil {
		if err := t.connect(ctx); err != nil {
			return err
		}
	}
	if _, err := t.command(ctx, "write memory"); err != nil {
		t.drop()
		return err
	}
	return nil
}

// configSlot turns GE0/1/2 into the quoted slot form the config parser
// expects: `"0/1/2"`.
func configSlot(ifName string) (string, bool) {
	rest, ok := strings.CutPrefix(ifName, "GE")
	if !ok || !rePortHeader.MatchString(ifName) {
		return "", false
	}
	return `"` + rest + `"`, true
}
