package apcbackups

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/TechBlueprints/disunified/internal/drivers/apcnmc"
)

// ApplyOutlets switches the switched outlet groups to match desired: a
// strict diff against the last poll, one two-step form post carrying every
// change at once (the card's form takes all groups in one go). Main groups
// are refused with one log line -- they are on whenever the UPS is, and the
// card offers no relay for them. Names are not written: the controller
// pushes none, and the card's names are the operator's labels.
func (c *Collector) ApplyOutlets(ctx context.Context, desired []devicemodel.OutletDesired) (int, error) {
	actions, changed, err := c.plan(desired)
	if err != nil || len(actions) == 0 {
		return 0, err
	}
	if _, err := c.r.Control(ctx, actions); err != nil {
		return 0, fmt.Errorf("apc-backups: %w", err)
	}
	// The card switches immediately; the next poll reads the state back.
	// In a copy: the loop and the NUT server read the snapshot handed out.
	c.mu.Lock()
	if c.last != nil {
		snap := *c.last
		snap.Outlets = slices.Clone(snap.Outlets)
		for i, o := range snap.Outlets {
			for _, d := range desired {
				if d.Index == o.Index && o.Switchable && !shedHold(c.last, o, d.On) {
					snap.Outlets[i].On = d.On
				}
			}
		}
		c.last = &snap
	}
	c.mu.Unlock()
	return changed, nil
}

// shedHold reports a group that stays off while the unit is on battery, as in
// apc-ups: switching it on would spend the battery that keeps the rest up.
func shedHold(last *devicemodel.Snapshot, have devicemodel.Outlet, on bool) bool {
	return on && !have.On && last.System.Battery != nil && last.System.Battery.OnBattery
}

// PlanOutlets reports which outlets ApplyOutlets would switch.
func (c *Collector) PlanOutlets(desired []devicemodel.OutletDesired) []int {
	c.mu.Lock()
	last, rows := c.last, c.rows
	c.mu.Unlock()
	if last == nil {
		return nil
	}
	var out []int
	for _, d := range desired {
		for i, o := range last.Outlets {
			if o.Index == d.Index && i < len(rows) && rows[i].Kind == "SOG" && o.On != d.On && !shedHold(last, o, d.On) {
				out = append(out, d.Index)
			}
		}
	}
	return out
}

// plan turns the desired state into the card's form actions.
func (c *Collector) plan(desired []devicemodel.OutletDesired) (map[int]string, int, error) {
	c.mu.Lock()
	last, rows := c.last, c.rows
	c.mu.Unlock()
	if last == nil {
		return nil, 0, fmt.Errorf("apc-backups: no snapshot yet")
	}
	actions := map[int]string{}
	changed := 0
	for _, d := range desired {
		found := false
		for i, o := range last.Outlets {
			if o.Index != d.Index {
				continue
			}
			found = true
			if i >= len(rows) {
				break
			}
			if rows[i].Kind != "SOG" {
				if o.On != d.On {
					c.warnOnce(fmt.Sprintf("mog-%d", d.Index), "outlet %d is a main outlet group: always on with the UPS, no relay; the controller's request to switch it %s is refused", d.Index, map[bool]string{true: "on", false: "off"}[d.On])
				}
				break
			}
			if o.On == d.On {
				break
			}
			if shedHold(last, o, d.On) {
				c.warnOnce(fmt.Sprintf("on-battery-%d", d.Index), "outlet %d is off and the unit is on battery: not switched on until mains is back", d.Index)
				break
			}
			code := codeOff
			if d.On {
				code = codeOn
			}
			actions[rows[i].N] = code
			changed++
		}
		if !found {
			c.warnOnce(fmt.Sprintf("unknown-%d", d.Index), "outlet %d is not one the UPS reports; ignored", d.Index)
		}
	}
	return actions, changed, nil
}

// CycleOutlet power-cycles a switched group: the card's own Reboot action
// (off, then on after the group's reboot duration).
func (c *Collector) CycleOutlet(ctx context.Context, idx int) error {
	c.mu.Lock()
	last, rows := c.last, c.rows
	c.mu.Unlock()
	if last == nil {
		return fmt.Errorf("apc-backups: no snapshot yet")
	}
	for i, o := range last.Outlets {
		if o.Index != idx {
			continue
		}
		if i >= len(rows) || rows[i].Kind != "SOG" {
			return fmt.Errorf("apc-backups: outlet %d is a main outlet group; it cannot be power-cycled", idx)
		}
		if _, err := c.r.Control(ctx, map[int]string{rows[i].N: codeReboot}); err != nil {
			return fmt.Errorf("apc-backups: %w", err)
		}
		return nil
	}
	return fmt.Errorf("apc-backups: outlet %d is not one the UPS reports", idx)
}

// ApplyAddress sets the card's own TCP/IP configuration from the
// controller's IP Settings through a partial config.ini over FTP, exactly
// as the apc-pdu driver does: the section must carry Override= with the
// card's MAC or the card ignores it; the change applies live, no reboot.
// A diff: the card's current mode and address are compared first. The
// upload takes its turn at the card's gate with the syslog and clock
// uploads, as on the PDU: within a settle time of another it is not made,
// and the error says so (either a static address or a switch to DHCP goes a
// cycle later).
func (c *Collector) ApplyAddress(ctx context.Context, d devicemodel.AddressDesired) (bool, error) {
	c.mu.Lock()
	last, dhcp, cardGW := c.last, c.dhcp, c.cardGW
	c.mu.Unlock()
	if last == nil {
		return false, fmt.Errorf("apc-backups: no snapshot yet")
	}
	if c.MAC == "" {
		return false, fmt.Errorf("apc-backups: options.mac (the card's MAC) is required to address the card: the config.ini section is ignored without it")
	}
	if d.DHCP {
		if dhcp {
			return false, nil
		}
		if !c.takeUpload() {
			return false, fmt.Errorf("apc-backups: %s; the switch to DHCP is written on a later cycle", apcnmc.Busy)
		}
		if err := c.r.PutConfig(ctx, tcpipConfig(c.MAC, "DHCP Only", "", "", "")); err != nil {
			return false, fmt.Errorf("apc-backups: %w", err)
		}
		c.mu.Lock()
		c.dhcp = true
		c.mu.Unlock()
		return true, nil
	}
	if d.IP == "" || d.PrefixLen <= 0 {
		return false, fmt.Errorf("apc-backups: static address without an IP and prefix length")
	}
	gw := d.Gateway
	if gw == "" {
		// The push carried no route (the power path never does): the
		// operator's options.gateway, else the gateway of the site's network
		// for the new address.
		gw = c.GatewayFor(ctx, d.IP)
	}
	if gw == "" {
		gw = cardGW // keep whatever the card holds rather than blank it
	}
	if gw == "" {
		c.warnOnce("no-gateway", "static IP Settings carry no gateway, no site network holds %s and options.gateway is not set: the card will have none (on-subnet only)", d.IP)
	}
	cur := last.System.Addresses
	if !dhcp && len(cur) == 1 && cur[0].IP == d.IP && cur[0].PrefixLen == d.PrefixLen && cardGW == gw {
		return false, nil
	}
	if !c.takeUpload() {
		return false, fmt.Errorf("apc-backups: %s; the static address %s/%d is written on a later cycle", apcnmc.Busy, d.IP, d.PrefixLen)
	}
	if err := c.r.PutConfig(ctx, tcpipConfig(c.MAC, "Manual", d.IP, maskFromPrefix(d.PrefixLen), gw)); err != nil {
		return false, fmt.Errorf("apc-backups: %w", err)
	}
	c.mu.Lock()
	c.dhcp = false
	c.cardGW = gw
	c.mu.Unlock()
	return true, nil
}

// ApplySyslog points the card's syslog at the controller's remote syslog
// host (nil: syslog off) through a partial syslog section in config.ini,
// as the apc-pdu driver does. Only keys the card's own section has are
// written: the committed fixture keeps four sections and no syslog one, so
// the AOS 6.0.1 spelling is taken from the card at Start (and logged there)
// rather than assumed; a card whose section is missing or spelled otherwise
// is left alone with one log line.
func (c *Collector) ApplySyslog(ctx context.Context, hosts []string) (bool, error) {
	changed, err := c.syslog.Apply(ctx, hosts)
	if err != nil {
		return false, fmt.Errorf("apc-backups: %w", err)
	}
	return changed, nil
}

// ApplyClock sets the card's time zone, daylight saving and NTP servers to
// the controller's through a partial [SystemDate/Time], as the apc-pdu
// driver does; AOS 6.0.1 has NTPManualOverride beside the PDU's keys, set
// on with the servers so a DHCP lease's NTP servers do not replace them
// (docs/drivers/apc-backups.md §9).
func (c *Collector) ApplyClock(ctx context.Context, clk devicemodel.Clock) (bool, error) {
	changed, err := c.clock.Apply(ctx, clk)
	if err != nil {
		return false, fmt.Errorf("apc-backups: %w", err)
	}
	return changed, nil
}

// tcpipConfig renders the [NetworkTCP/IP] partial; mask and gateway are
// omitted when empty (a DHCP switch needs neither).
func tcpipConfig(mac, mode, ip, mask, gw string) []byte {
	var b strings.Builder
	b.WriteString("[NetworkTCP/IP]\r\n")
	b.WriteString("Override=" + strings.ToUpper(strings.ReplaceAll(mac, ":", " ")) + "\r\n")
	b.WriteString("BootMode=" + mode + "\r\n")
	if ip != "" {
		b.WriteString("SystemIP=" + ip + "\r\n")
	}
	if mask != "" {
		b.WriteString("SubnetMask=" + mask + "\r\n")
	}
	if gw != "" {
		b.WriteString("DefaultGateway=" + gw + "\r\n")
	}
	return []byte(b.String())
}

func maskFromPrefix(n int) string {
	if n < 0 || n > 32 {
		return ""
	}
	return net.IP(net.CIDRMask(n, 32)).String()
}
