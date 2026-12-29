package aristaeos

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// addressSession is the prefix of the configuration session an address change
// is made in (sessionName adds a suffix per change).
// A session lets the whole change land at once and, with a commit timer, be
// undone by the switch itself if the bridge never confirms it.
const addressSession = "dui-address"

// sessionName is the name of the configuration session for one change: the
// prefix (addressSession, aclSession) and a suffix of its own. EOS keeps the
// last completed session by name (`show configuration sessions`: "Maximum
// number of completed sessions: 1" on 4.26.14M) and refuses to enter a
// session of that name again: the second ACL change of the deployed bridge
// failed with "Cannot enter session dui-acl, it is already complete" and
// could not abort it ("Too late to abort; session already committed"), live
// on 2026-11-14 (docs/drivers/arista-eos.md §9.3). A fixed name therefore
// works once per switch. `no configure session NAME` deletes a completed
// session, but it fails for a name that does not exist ("Cannot delete
// non-existent session"), so the driver never relies on it.
func sessionName(prefix string) string { return prefix + "-" + sessionSuffix() }

// sessionSeq makes two names drawn in the same millisecond differ.
var sessionSeq atomic.Uint32

// sessionSuffix is the part of a session name that differs per change.
// Tests replace it.
var sessionSuffix = timeSessionSuffix

// timeSessionSuffix is the time in milliseconds and a sequence number, in
// base 36.
func timeSessionSuffix() string {
	return strconv.FormatInt(time.Now().UnixMilli(), 36) + strconv.FormatUint(uint64(sessionSeq.Add(1)%36), 36)
}

// commitTimer is how long the switch waits for confirmation before reverting
// an address change. Long enough for a fresh eAPI dial and one command; short
// enough that a wrong address does not keep the switch unreachable.
const commitTimer = "00:02:00"

// ApplyAddress sets the switch's own management address from the
// controller's IP Settings. Only a static setting reaches here (the loop
// never forwards the DHCP default), and it goes to the interface carrying
// the address the bridge itself connects through.
//
// An address change severs the bridge's own connection, so it is made in a
// configuration session committed with a timer (`commit timer`, verified on
// 4.26.14M): the switch applies it at once and reverts it unless confirmed.
// The driver then dials the switch at the new address, and only if `show
// version` answers there does it confirm the session, persist, and switch
// its own transport over. If the new address does not answer, it returns an
// error and leaves the timer to put the old address back.
//
// It is a diff against the running configuration, so re-sending what the
// switch already has does nothing.
func (c *Collector) ApplyAddress(ctx context.Context, d devicemodel.AddressDesired) (bool, error) {
	unlock, err := c.lockApply(ctx)
	if err != nil {
		return false, fmt.Errorf("eos address: %w", err)
	}
	defer unlock()
	if d.DHCP {
		// A move to DHCP cannot be confirmed: the driver confirms an address
		// change by dialling the new address, and a lease is not knowable in
		// advance. Rather than commit a change it cannot verify, it declines.
		return false, devicemodel.AddressDeclined(fmt.Errorf("arista-eos: the controller wants this switch on DHCP; a DHCP address cannot be confirmed before the session's timer reverts it, so the switch keeps its static address -- set it to static in the controller, or move it by hand"))
	}
	if d.IP == "" || d.PrefixLen <= 0 {
		return false, fmt.Errorf("arista-eos: static address without an IP and prefix length")
	}
	c.mu.Lock()
	last, host, dns := c.last, c.host, append([]string(nil), c.nameServers...)
	c.mu.Unlock()
	if last == nil {
		return false, fmt.Errorf("arista-eos: no snapshot yet")
	}
	iface, cur := managementInterface(last, host)
	if iface == "" {
		return false, fmt.Errorf("arista-eos: no interface carries the bridge's own target %s; not changing an address blind", host)
	}
	wantDNS := append([]string(nil), d.DNS...)
	sort.Strings(wantDNS)
	sameDNS := len(wantDNS) == 0 || strings.Join(wantDNS, ",") == strings.Join(dns, ",")
	if cur.IP == d.IP && cur.PrefixLen == d.PrefixLen && (d.Gateway == "" || d.Gateway == last.System.Gateway) && sameDNS {
		return false, nil
	}

	session := sessionName(addressSession)
	cmds := []string{"enable", "configure session " + session,
		"interface " + iface, fmt.Sprintf("ip address %s/%d", d.IP, d.PrefixLen), "exit"}
	if d.Gateway != "" && d.Gateway != last.System.Gateway {
		if last.System.Gateway != "" {
			cmds = append(cmds, "no ip route 0.0.0.0/0 "+last.System.Gateway)
		}
		cmds = append(cmds, "ip route 0.0.0.0/0 "+d.Gateway)
	}
	if !sameDNS {
		for _, s := range dns {
			cmds = append(cmds, "no ip name-server vrf default "+s)
		}
		for _, s := range wantDNS {
			cmds = append(cmds, "ip name-server vrf default "+s)
		}
	}
	cmds = append(cmds, "commit timer "+commitTimer)
	c.logConfig(cmds)
	c.timedCommit()
	commitCtx, cancel := ctx, context.CancelFunc(func() {})
	if !c.local && d.IP != cur.IP {
		// The switch has moved before it answers: no answer is the usual end
		// of this command, and the budget must last for the confirmation.
		commitCtx, cancel = context.WithTimeout(ctx, addressCommitWait)
	}
	err = c.t.Configure(commitCtx, cmds)
	cancel()
	if err != nil && refused(err) {
		// The session stays open until it is aborted, and EOS holds five.
		abort := []string{"enable", "configure session " + session + " abort"}
		c.logConfig(abort)
		if aerr := c.t.Configure(ctx, abort); aerr != nil {
			return false, fmt.Errorf("arista-eos: address change: %w (aborting session %s: %v)", err, session, aerr)
		}
		c.commitSettled()
		return false, fmt.Errorf("arista-eos: address change: %w", err)
	}
	if err != nil {
		if ctx.Err() != nil {
			return false, fmt.Errorf("arista-eos: address change in session %s: %w; the switch reverts it in %s", session, err, commitTimer)
		}
		c.logf("arista-eos: no answer to the address change (%v): it may have moved the switch; checking %s", err, d.IP)
	}

	// Confirm through whichever transport reaches the switch after the
	// change. Same address: the current one. New address: a fresh dial that
	// must answer first, or the switch reverts on its own.
	confirmVia := c.t
	if c.local {
		// On the switch itself the socket never moves: the proof is that
		// the switch reaches the controller from the new address (and over
		// the new gateway), or the timer puts the old one back.
		if c.probe == nil || c.probeAddr == "" {
			return false, fmt.Errorf("arista-eos: address changed to %s in session %s, but there is no probe address to confirm it against (options.probe); the switch will revert in %s", d.IP, session, commitTimer)
		}
		if err := c.probe(ctx, c.probeAddr, d.IP); err != nil {
			return false, fmt.Errorf("arista-eos: the switch does not reach %s from %s (%v); leaving session %s to revert in %s", c.probeAddr, d.IP, err, session, commitTimer)
		}
	} else if d.IP != cur.IP {
		if c.redial == nil {
			return false, fmt.Errorf("arista-eos: address changed to %s in session %s, but this transport cannot be re-dialled to confirm it; the switch will revert in %s", d.IP, session, commitTimer)
		}
		nt := c.redial(d.IP)
		if _, err := nt.Run(ctx, []string{"enable", "show version"}); err != nil {
			_ = nt.Close()
			return false, fmt.Errorf("arista-eos: the switch does not answer at %s (%v); leaving session %s to revert in %s", d.IP, err, session, commitTimer)
		}
		confirmVia = nt
	}
	confirm := []string{"enable", "configure session " + session + " commit", "write memory"}
	c.logConfig(confirm)
	if err := confirmVia.Configure(ctx, confirm); err != nil {
		if confirmVia != c.t {
			_ = confirmVia.Close()
		}
		return false, fmt.Errorf("arista-eos: confirm session %s: %w", session, err)
	}
	c.commitSettled()
	c.mu.Lock()
	if confirmVia != c.t {
		_ = c.t.Close()
		c.t, c.host = confirmVia, d.IP
	}
	if c.local {
		c.host = d.IP
	}
	if d.Gateway != "" {
		last.System.Gateway = d.Gateway
	}
	if !sameDNS {
		c.nameServers = wantDNS
	}
	for i := range last.System.Addresses {
		if last.System.Addresses[i].Iface == iface {
			last.System.Addresses[i].IP, last.System.Addresses[i].PrefixLen = d.IP, d.PrefixLen
		}
	}
	c.mu.Unlock()
	return true, nil
}

// addressCommitWait bounds the wait for the answer to an address change made
// over the address that goes away.
const addressCommitWait = 8 * time.Second

// refused reports EOS's own answer to a batch, an error, as against a
// connection that gave none.
func refused(err error) bool {
	var r *rpcError
	return errors.As(err, &r) || errors.Is(err, errRejected)
}

// managementInterface is the interface whose primary address is the one the
// bridge connects to, with that address.
func managementInterface(snap *devicemodel.Snapshot, host string) (string, devicemodel.IfAddress) {
	for _, a := range snap.System.Addresses {
		if a.IP == host {
			return a.Iface, a
		}
	}
	return "", devicemodel.IfAddress{}
}

// addressingFromRunningConfig reads the switch's default gateway, its name
// servers, and whether the management interface takes its address from
// DHCP, out of the structured running configuration.
func addressingFromRunningConfig(rc showRunningConfig, mgmtIface string) (gateway string, dns []string, dhcp bool) {
	for k, sec := range rc.Cmds {
		switch {
		case strings.HasPrefix(k, "ip route 0.0.0.0/0 "):
			gateway = strings.Fields(strings.TrimPrefix(k, "ip route 0.0.0.0/0 "))[0]
		case strings.HasPrefix(k, "ip name-server "):
			f := strings.Fields(k)
			dns = append(dns, f[len(f)-1])
		case k == "interface "+mgmtIface && sec != nil:
			for line := range sec.Cmds {
				if strings.HasPrefix(line, "ip address dhcp") {
					dhcp = true
				}
			}
		}
	}
	sort.Strings(dns)
	return gateway, dns, dhcp
}

// logConfig echoes a config batch to the driver's log, the way ApplyPorts does.
func (c *Collector) logConfig(cmds []string) {
	if c.Log != nil {
		c.Log.Printf("arista: %s", strings.Join(cmds, " / "))
	}
}
