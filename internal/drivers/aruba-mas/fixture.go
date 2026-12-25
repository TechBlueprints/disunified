package arubamas

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// FixtureTransport serves captured CLI output from a directory, the name a
// command's capture: spaces -> "-", "/" -> "_" (`show interface status` is
// show-interface-status.txt), the convention in docs/adding-a-device.md.
type FixtureTransport struct {
	Dir   string
	Runs  [][]string
	mu    sync.Mutex
	cache map[string]string
}

// NewFixtureTransport serves docs/fixtures/<dir>.
func NewFixtureTransport(dir string) *FixtureTransport {
	return &FixtureTransport{Dir: dir, cache: map[string]string{}}
}

func fixtureName(cmd string) string {
	return strings.NewReplacer(" ", "-", "/", "_").Replace(cmd) + ".txt"
}

// Run implements Transport.
func (f *FixtureTransport) Run(_ context.Context, cmds []string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Runs = append(f.Runs, cmds)
	out := make([]string, 0, len(cmds))
	for _, c := range cmds {
		s, ok := f.cache[c]
		if !ok {
			b, err := os.ReadFile(filepath.Join(f.Dir, fixtureName(c)))
			if err != nil {
				return nil, fmt.Errorf("aruba-mas fixture: %w", err)
			}
			s = strings.ReplaceAll(string(b), "\r\n", "\n")
			f.cache[c] = s
		}
		out = append(out, s)
	}
	return out, nil
}

// Close implements Transport.
func (f *FixtureTransport) Close() error { return nil }
