package aristaeos

import (
	"context"
	"fmt"
	"slices"
	"time"
)

// A timed commit (commit timer) runs before it is confirmed, and `write
// memory` saves whatever runs: a port batch in those two minutes would put an
// unconfirmed change -- one the switch is about to take back because it cut
// the bridge off -- into the startup configuration, where the next reboot
// finds it with no timer. So nothing is saved while one is open.

// commitOpen is commitTimer with a margin for the two clocks.
const commitOpen = 2*time.Minute + 5*time.Second

// timedCommit marks a commit under the timer, before it is sent: its answer
// may be lost.
func (c *Collector) timedCommit() {
	c.mu.Lock()
	c.unconfirmed = time.Now().Add(commitOpen)
	c.mu.Unlock()
}

// commitSettled marks it confirmed or aborted.
func (c *Collector) commitSettled() {
	c.mu.Lock()
	c.unconfirmed = time.Time{}
	c.mu.Unlock()
}

// configure is every batch but the timed commits' own.
func (c *Collector) configure(ctx context.Context, cmds []string) error {
	c.mu.Lock()
	until := c.unconfirmed
	c.mu.Unlock()
	if left := time.Until(until); left > 0 && slices.Contains(cmds, "write memory") {
		return fmt.Errorf("not written: a change the switch may still take back is running, and saving now would keep it; free in %s", left.Round(time.Second))
	}
	return c.t.Configure(ctx, cmds)
}
