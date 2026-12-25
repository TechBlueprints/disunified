package arubamas

import (
	"context"
	"strings"
)

// The switch's configuration is the source of truth for a port's label, and
// `description` is how it is written. LLDP is the only place a port learns
// what is actually plugged into it, so when the two disagree the description
// is corrected from the neighbour and saved. The UniFi view of this switch is
// read-only, so nothing but the switch itself can bring a new or renamed host
// into the controller's port names.
//
// "Agree" is deliberately generous: a description counts as naming the
// neighbour when it contains the neighbour's short name (the first label of
// its system name, case-insensitively). An operator's annotation around that
// name survives — "Drogon01 10GBE", "Drogon04 | PP4" and "crow.got.com" all
// keep their port when LLDP says drogon01.gravyflex.ca, drogon04.gravyflex.ca
// and Crow. Only a port whose description names something else (or nothing)
// is rewritten.
//
// A port with no LLDP neighbour is left alone: silence is not evidence that a
// description is wrong, and a description on a port whose neighbour does not
// speak LLDP is the only record of what is there.

// Describer writes a port's description to the switch. Only some transports
// can (the live SSH one); a fixture cannot, which keeps the reconciler from
// changing what captured output describes.
type Describer interface {
	// SetDescription sets one interface's description, replacing any it has.
	SetDescription(ctx context.Context, ifName, desc string) error
}

// descriptionChange is one pending rewrite.
type descriptionChange struct {
	IfName string
	Want   string
	Had    string
}

// reconcileDescriptions compares each port LLDP reports a neighbour on with
// the description the switch's configuration holds for it, and returns the
// rewrites it wants. A description ArubaOS filled with the generated
// interface name reads as empty in ifaceBlock.Desc (parseInterfaces drops
// it), so an undescribed port is one with no description.
func reconcileDescriptions(ifaces map[string]*ifaceBlock, lldp []lldpRow) []descriptionChange {
	var out []descriptionChange
	for _, row := range lldp {
		name := row.Local
		if portIndexOf(name) == 0 {
			continue // MGMT, or a slot this model does not draw
		}
		short := shortName(row.SystemName)
		if short == "" {
			continue // a neighbour that advertises no name names nothing
		}
		blk, ok := ifaces[name]
		if !ok || blk == nil {
			continue
		}
		if namesHost(blk.Desc, short) {
			continue
		}
		out = append(out, descriptionChange{IfName: name, Want: row.SystemName, Had: blk.Desc})
	}
	return out
}

// shortName is the first label of an advertised system name: "Crow" for
// "Crow.got.com", "drogon02.gravyflex.ca" for the FQDN.
func shortName(system string) string {
	if i := strings.IndexByte(system, '.'); i > 0 {
		return system[:i]
	}
	return strings.TrimSpace(system)
}

// namesHost reports whether a description identifies the host whose short
// name is short.
func namesHost(desc, short string) bool {
	if desc == "" {
		return false
	}
	return strings.Contains(strings.ToLower(desc), strings.ToLower(short))
}

// applyDescriptions writes the rewrites and returns the interfaces that now
// carry their LLDP name. Writes are all-or-nothing: one failure stops the
// batch, because a switch mid-edit is worse than one left for the next poll.
func (c *collector) applyDescriptions(ctx context.Context, changes []descriptionChange) map[string]string {
	d, ok := c.tr.(Describer)
	if !ok || len(changes) == 0 {
		return nil
	}
	done := make(map[string]string, len(changes))
	for _, ch := range changes {
		if err := d.SetDescription(ctx, ch.IfName, ch.Want); err != nil {
			// The port keeps what it had, and the next poll asks again.
			c.logf("[aruba-mas] %s: description %q -> %q: %v (kept the old one; retried next poll)", ch.IfName, ch.Had, ch.Want, err)
			return done
		}
		done[ch.IfName] = ch.Want
		c.noteReplaced(ch)
		c.logf("[aruba-mas] %s: description %q -> %q from LLDP", ch.IfName, ch.Had, ch.Want)
	}
	return done
}

// noteReplaced remembers, per port, the description the switch had before
// the reconciler rewrote it. The controller's override for that port still
// holds the old text; offering it as one of the port's default names is what
// lets the provisioner replace it instead of taking it for an operator's own
// label (see DefaultPortNames).
func (c *collector) noteReplaced(ch descriptionChange) {
	idx := portIndexOf(ch.IfName)
	if idx == 0 || ch.Had == "" {
		return
	}
	c.descMu.Lock()
	defer c.descMu.Unlock()
	if c.replaced == nil {
		c.replaced = map[int]string{}
	}
	c.replaced[idx] = ch.Had
}

// saveDescriptions persists descriptions to the running configuration. The
// switch applies a description immediately but keeps it only after
// `write memory`, so a rewrite that is not saved is lost at the next reload.
func (c *collector) saveDescriptions(ctx context.Context) error {
	s, ok := c.tr.(interface {
		SaveConfig(ctx context.Context) error
	})
	if !ok {
		return nil
	}
	return s.SaveConfig(ctx)
}

// logf is nil-safe logging for the reconciler.
func (c *collector) logf(format string, args ...any) {
	if c != nil && c.Log != nil {
		c.Log.Printf(format, args...)
	}
}
