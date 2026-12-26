package tplinkeasysmart

import (
	"context"
	"fmt"
	"net"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// ApplyAddress implements devicemodel.AddressController: the controller's IP
// Settings are written to the switch itself with the vendor utility's own
// set, so the address the controller shows is the address the switch has.
//
// The set is one packet: a fresh write token (TLV 2305) in the header, the
// credentials (TLVs 512/514, NUL-terminated — the utility sends the password
// on every change), then TLV 9 and the address fields, then TLV 2304 to save
// it to flash so the address survives a power cycle.
//
// TLV 9 (the DHCP flag) must come FIRST among the identity TLVs. Verified on
// firmware 1.1.2: 9 followed by 4/5/6 is accepted (error 0), while the same
// fields in ascending order 4/5/6/9, in any other order, or one at a time,
// are refused with undocumented error code 3. That code is the identity
// block's "fields in the wrong order" answer, not a credential failure:
// the same packet with the credentials omitted or wrong is refused only
// after it authenticates. Writes to the other settable TLVs (17152, 8192,
// 4352, 16640, 4608) are accepted in any order, which is how the token,
// credential and framing paths were ruled out as the cause.
//
// DHCP is written as flag 1 with the address fields left as they are: the
// switch releases its static address and takes a lease, so the address this
// bridge dials is stale until the lease is known — the loop says so. A lease
// that never arrives cannot be confirmed by dialling it, so it is not
// declared here; the address is confirmed on the next collect.
//
// A static address is written only when the bridge has an interface on its
// subnet: the driver itself reaches the switch by broadcast from anywhere,
// but every later dial goes by unicast, and an address the bridge cannot
// route to would take the switch off the network. The write is then read
// back and must be the address asked for.
func (c *Collector) ApplyAddress(ctx context.Context, d devicemodel.AddressDesired) (bool, error) {
	if !d.DHCP {
		if d.IP == "" || d.PrefixLen <= 0 {
			return false, fmt.Errorf("tplink-easysmart: static address without an IP and prefix length")
		}
		if net.ParseIP(d.IP) == nil || net.ParseIP(d.IP).To4() == nil {
			return false, fmt.Errorf("tplink-easysmart: %q is not an IPv4 address", d.IP)
		}
		if d.Gateway != "" && net.ParseIP(d.Gateway).To4() == nil {
			return false, fmt.Errorf("tplink-easysmart: gateway %q is not an IPv4 address", d.Gateway)
		}
		if err := onLink(d.IP, d.PrefixLen); err != nil {
			return false, devicemodel.AddressDeclined(err)
		}
	}

	cur, err := c.identity()
	if err != nil {
		return false, err
	}
	if cur.DHCP == d.DHCP {
		if d.DHCP {
			return false, nil
		}
		if cur.IP == d.IP && maskPrefix(cur.Netmask) == d.PrefixLen && (d.Gateway == "" || cur.Gateway == d.Gateway) {
			return false, nil
		}
	}

	// TLV 9 first, then the address fields it governs, then the save flag.
	// The address fields travel even when the switch goes to DHCP: TLV 9
	// alone (or with only the save flag) is refused with error 3, so the
	// set is always 9,4,5,6. On DHCP the switch discards the address and
	// takes a lease; with them absent it refuses the set.
	tlvs := []tlv{{Type: tlvDHCP, Value: []byte{0}}}
	if d.DHCP {
		tlvs[0].Value[0] = 1
	}
	ip, mask, gw := d.IP, net.IP(net.CIDRMask(d.PrefixLen, 32)), d.Gateway
	if d.DHCP {
		// The current address, which the switch ignores once DHCP is on.
		ip, mask, gw = cur.IP, net.ParseIP(cur.Netmask), cur.Gateway
	}
	if ip != "" && mask != nil {
		v4 := net.ParseIP(ip).To4()
		if v4 == nil {
			return false, fmt.Errorf("tplink-easysmart: %q is not an IPv4 address", ip)
		}
		tlvs = append(tlvs, tlv{Type: tlvIP, Value: v4},
			tlv{Type: tlvNetmask, Value: net.IP(mask.To4())})
		if gw != "" && gw != "0.0.0.0" {
			if g := net.ParseIP(gw).To4(); g != nil {
				tlvs = append(tlvs, tlv{Type: tlvGateway, Value: g})
			}
		}
	}
	tlvs = append(tlvs, tlv{Type: tlvSaveToFlash, Value: []byte{1}})

	if err := c.set(tlvs); err != nil {
		return false, err
	}
	if d.DHCP {
		return true, nil
	}
	return true, c.confirm(ctx, d)
}

// identity reads the whole identity block (the get of TLV 2 returns TLVs 1-9).
func (c *Collector) identity() (Info, error) {
	p, err := c.get(tlvDescription)
	if err != nil {
		return Info{}, err
	}
	return ParseInfo(p), nil
}

// set sends one authenticated config-write set: a fresh token, the
// credentials, then tlvs.
func (c *Collector) set(tlvs []tlv) error {
	tp, err := c.tr.Exchange(opGet, 0, []tlv{{Type: tlvWriteToken}})
	if err != nil {
		return fmt.Errorf("tplink-easysmart: token: %w", err)
	}
	token := tp.Header.Token
	if token == 0 {
		return fmt.Errorf("tplink-easysmart: switch issued no write token")
	}
	body := []tlv{
		{Type: tlvUsername, Value: append([]byte(c.username), 0)},
		{Type: tlvPassword, Value: append([]byte(c.password), 0)},
	}
	body = append(body, tlvs...)
	r, err := c.tr.Exchange(opSet, token, body)
	if err != nil {
		return fmt.Errorf("tplink-easysmart: set: %w", err)
	}
	switch r.Header.ErrorCode {
	case errOK:
		c.token = token
		return nil
	case errTokenOrder:
		return fmt.Errorf("tplink-easysmart: the switch refused the set (error code %d): the identity block must lead with the DHCP flag (TLV 9)", r.Header.ErrorCode)
	}
	return fmt.Errorf("tplink-easysmart: the switch refused the set: error code %d (%s)", r.Header.ErrorCode, errName(r.Header.ErrorCode))
}

// confirm reads the identity back and requires the address that was written.
// The switch keeps answering while it applies a static address, so a few
// reads cover the moment it does.
func (c *Collector) confirm(ctx context.Context, d devicemodel.AddressDesired) error {
	var last Info
	for range 6 {
		cur, err := c.identity()
		if err == nil {
			last = cur
			if !cur.DHCP && cur.IP == d.IP && maskPrefix(cur.Netmask) == d.PrefixLen {
				return nil
			}
		}
		select {
		case <-time.After(500 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return fmt.Errorf("tplink-easysmart: the set was accepted, but the switch reports %s/%d with DHCP %v, not %s/%d",
		last.IP, maskPrefix(last.Netmask), last.DHCP, d.IP, d.PrefixLen)
}

// onLink requires an interface of this host on the address's subnet: every
// later dial to the switch is a unicast one, and the driver's own broadcast
// would not save it.
func onLink(ip string, prefix int) error {
	target := net.ParseIP(ip).To4()
	ifaces, err := net.Interfaces()
	if err != nil {
		return fmt.Errorf("tplink-easysmart: list interfaces: %w", err)
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			n, ok := a.(*net.IPNet)
			if !ok || n.IP.To4() == nil {
				continue
			}
			ones, _ := n.Mask.Size()
			if ones != prefix {
				continue
			}
			if n.IP.Mask(n.Mask).Equal(target.Mask(n.Mask)) {
				return nil
			}
		}
	}
	return fmt.Errorf("tplink-easysmart: %s/%d is not on a subnet this bridge has an interface on; the switch would be unreachable by unicast after the change", ip, prefix)
}
