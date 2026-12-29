package podman

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// A poll in which podman did not answer is an error, and every container
// keeps its port.
func TestAnEmptyPodmanAnswerIsNotNoContainers(t *testing.T) {
	for _, sec := range []string{"ps", "networks"} {
		fr, err := NewFixtureRunner("../../../docs/fixtures/podman-5.8.2/collect.txt")
		if err != nil {
			t.Fatal(err)
		}
		c := NewCollector(fr)
		ctx := context.Background()
		if _, err := c.Start(ctx); err != nil {
			t.Fatal(err)
		}
		slots, body, n := fr.Section("slots"), fr.Section(sec), len(fr.Commands)
		fr.SetSection(sec, "")
		if _, err := c.Collect(ctx); err == nil {
			t.Errorf("empty %s: no error", sec)
		}
		fr.SetSection(sec, body)
		if _, err := c.Collect(ctx); err != nil {
			t.Fatal(err)
		}
		if fr.Section("slots") != slots || len(fr.Commands) != n {
			t.Errorf("empty %s: wrote %q", sec, fr.Commands[n:])
		}
	}
}

// The kernel's idle count can go back by a tick.
func TestCPUPercentStaysInRange(t *testing.T) {
	fr, err := NewFixtureRunner("../../../docs/fixtures/podman-5.8.2/collect.txt")
	if err != nil {
		t.Fatal(err)
	}
	c := NewCollector(fr)
	for _, stat := range []string{"cpu  1000 0 1000 50000 0 0 0 0 0 0", "cpu  1100 0 1000 49999 0 0 0 0 0 0"} {
		fr.SetSection("stat", stat)
		snap, err := c.Collect(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if p := snap.System.CPUPercent; p < 0 || p > 100 {
			t.Errorf("CPU %v %%", p)
		}
	}
}

// failRunner fails the commands that contain fail.
type failRunner struct {
	*FixtureRunner
	fail string
}

func (f *failRunner) Run(ctx context.Context, cmd, stdin string) (string, error) {
	if f.fail != "" && strings.Contains(cmd, f.fail) {
		return "", errors.New("exit status 1")
	}
	return f.FixtureRunner.Run(ctx, cmd, stdin)
}

func TestAFailedWriteIsRepeated(t *testing.T) {
	start := func(fail string) (*Collector, *failRunner) {
		t.Helper()
		fr, err := NewFixtureRunner("../../../docs/fixtures/podman-5.8.2/collect.txt")
		if err != nil {
			t.Fatal(err)
		}
		r := &failRunner{fr, fail}
		if fail == "mkdir" {
			fr.SetSection("slots", "")
		}
		c := NewCollector(r)
		if _, err := c.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		return c, r
	}
	ctx := context.Background()

	c, r := start("device reapply")
	a := c.last.System.Addresses[0]
	d := devicemodel.AddressDesired{IP: a.IP, PrefixLen: a.PrefixLen, Gateway: c.last.System.Gateway, DNS: []string{"192.0.2.1"}}
	if _, err := c.ApplyAddress(ctx, d); err == nil {
		t.Fatal("the failed reapply was not reported")
	}
	r.fail = ""
	for i, want := range []bool{true, false} {
		if _, err := c.Collect(ctx); err != nil {
			t.Fatal(err)
		}
		if changed, err := c.ApplyAddress(ctx, d); err != nil || changed != want {
			t.Errorf("apply %d after the failure: changed %v err %v", i+1, changed, err)
		}
	}

	c, r = start("mkdir")
	r.fail = ""
	if _, err := c.Collect(ctx); err != nil {
		t.Fatal(err)
	}
	if r.Section("slots") == "" {
		t.Error("the slot file was not written once the host took it")
	}
}
