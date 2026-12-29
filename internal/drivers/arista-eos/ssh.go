package aristaeos

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/TechBlueprints/disunified/internal/sshrun"
)

// SSH runs `show ... | json` over a CLI session. It authenticates with the
// running ssh-agent or a private key file, and verifies the host key against
// known_hosts, exactly like a shell `ssh admin@arista` would.
//
// EOS accepts several commands in one session separated by newlines and
// prints their outputs back to back; each `| json` output is one JSON
// document, so a streaming decoder splits them. A command EOS rejects prints
// an echo line and a `% ...` error instead of JSON, which is surfaced as an
// error for the whole batch.
//
// The connection is internal/sshrun's (keys, known_hosts, time limits).
type SSH struct{ *sshrun.SSH }

// NewSSH builds an SSH transport. addr may omit the port (22 is assumed).
func NewSSH(addr, user string) *SSH { return &SSH{sshrun.New(addr, user)} }

// errRejected is EOS refusing a command, as against a connection that failed.
var errRejected = errors.New("eos rejected a command")

// Configure runs cmds verbatim (no `| json`) in one session.
func (t *SSH) Configure(ctx context.Context, cmds []string) error {
	_, err := t.exec(ctx, cmds, false)
	return err
}

// ConfigureWarn implements ConfigWarner from the CLI's `! ` lines.
func (t *SSH) ConfigureWarn(ctx context.Context, cmds []string) ([]string, error) {
	out, err := t.exec(ctx, cmds, false)
	return cliWarnings(string(out)), err
}

// Run executes cmds (each suffixed with `| json`) in one session.
func (t *SSH) Run(ctx context.Context, cmds []string) ([]json.RawMessage, error) {
	out, err := t.exec(ctx, cmds, true)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(finiteJSON(out)))
	var results []json.RawMessage
	for _, c := range cmds {
		if isModeCommand(c) {
			results = append(results, json.RawMessage("{}")) // no output, like eAPI
			continue
		}
		if !dec.More() {
			return nil, fmt.Errorf("ssh: no JSON output for %q", c)
		}
		var m json.RawMessage
		if err := dec.Decode(&m); err != nil {
			return nil, fmt.Errorf("ssh: parsing output of %q: %w", c, err)
		}
		results = append(results, m)
	}
	if dec.More() {
		return nil, fmt.Errorf("ssh: more JSON documents than commands (%d)", len(cmds))
	}
	return results, nil
}

// isModeCommand reports commands that change CLI mode and print nothing.
func isModeCommand(c string) bool {
	switch strings.Fields(c + " x")[0] {
	case "enable", "configure", "end", "exit":
		return true
	}
	return false
}

// exec runs cmds in one session and returns stdout, failing on an EOS
// `% ...` error line.
func (t *SSH) exec(ctx context.Context, cmds []string, jsonOut bool) ([]byte, error) {
	var script strings.Builder
	for _, c := range cmds {
		script.WriteString(c)
		if jsonOut && !isModeCommand(c) {
			script.WriteString(" | json")
		}
		script.WriteString("\n")
	}
	stdout, err := t.SSH.Run(ctx, script.String(), "")
	out := []byte(stdout)
	if i := bytes.Index(out, []byte("\n% ")); i >= 0 || bytes.HasPrefix(out, []byte("% ")) {
		return nil, fmt.Errorf("%w: %s", errRejected, truncate(errorLine(out), 200))
	}
	if err != nil {
		return nil, fmt.Errorf("ssh run: %w", err)
	}
	return out, nil
}

func errorLine(out []byte) string {
	for _, line := range strings.Split(string(out), "\n") {
		if strings.HasPrefix(line, "% ") {
			return line
		}
	}
	return ""
}
