package tplinkeasysmart

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// Driver presents a TP-Link TL-SG108E V1 "Easy Smart" switch as a UniFi
// switch, read over the switch's own Easy Smart UDP protocol (the one
// TP-Link's Easy Smart Configuration Utility uses).
//
// Config: URL = the switch's address (host, host:port or udp://host — UDP
// 29808 when no port is given), Username + Password = the switch's web
// credentials (the factory default is admin/admin). Options:
//
//	host_mac    the host interface's MAC for the packet header
//	            (default: the outbound interface's own MAC)
//	timeout     reply timeout, e.g. "3s" (default 2s)
//	switch_mac  reply filter in colon form (default: any switch, the
//	            switch's MAC is learned from discovery)
//
// Verified on TL-SG108E hardware 1.0, firmware 1.1.2 Build 20141017
// Rel.50749. Phase 1: read-only — no write interface, no capability claims.
type Driver struct{}

func init() { devicemodel.RegisterDriver(Driver{}) }

func (Driver) Name() string { return "tplink-easysmart" }

func (Driver) Describe() string {
	return "TP-Link TL-SG108E Easy Smart switch over its native UDP protocol (udp://host, username/password); read-only"
}

// Open builds the UDP transport and collector; Start then runs discovery,
// login and the first read so a wrong address, model or password fails there.
func (Driver) Open(ctx context.Context, cfg devicemodel.DriverConfig) (devicemodel.Device, error) {
	host := strings.TrimSpace(cfg.URL)
	if host == "" {
		return nil, errors.New("tplink-easysmart: set url: the switch's host or host:port (UDP 29808)")
	}
	host = strings.TrimPrefix(host, "udp://")
	host = strings.TrimPrefix(host, "http://")
	host = strings.TrimSuffix(host, "/")
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(host, "29808")
	}
	addr, err := net.ResolveUDPAddr("udp4", host)
	if err != nil {
		return nil, fmt.Errorf("tplink-easysmart: resolve %q: %w", cfg.URL, err)
	}
	if cfg.Username == "" || cfg.Password == "" {
		return nil, errors.New("tplink-easysmart: set username and password (the switch's web credentials)")
	}
	hostMAC, err := localMAC(addr, cfg.Options["host_mac"])
	if err != nil {
		return nil, err
	}
	tr, err := NewUDPTransport(addr, hostMAC)
	if err != nil {
		return nil, err
	}
	tr.Broadcast = subnetBroadcast(addr)
	if sm := strings.TrimSpace(cfg.Options["switch_mac"]); sm != "" {
		m, err := parseMAC(sm)
		if err != nil {
			tr.Close()
			return nil, fmt.Errorf("tplink-easysmart: %w", err)
		}
		tr.SwitchMAC = m
	}
	if to := strings.TrimSpace(cfg.Options["timeout"]); to != "" {
		d, err := time.ParseDuration(to)
		if err != nil {
			tr.Close()
			return nil, fmt.Errorf("tplink-easysmart: timeout %q: %w", to, err)
		}
		tr.Timeout = d
	}
	c := NewCollector(tr, cfg.Username, cfg.Password)
	return c, nil
}

// localMAC returns the host MAC for the packet header: the option when
// given, else the MAC of the interface that routes to the switch.
func localMAC(addr *net.UDPAddr, override string) ([6]byte, error) {
	if override != "" {
		return parseMAC(override)
	}
	var zero [6]byte
	conn, err := net.DialUDP("udp4", nil, addr)
	if err != nil {
		return zero, fmt.Errorf("tplink-easysmart: no route to %s: %w", addr, err)
	}
	defer conn.Close()
	localIP := conn.LocalAddr().(*net.UDPAddr).IP
	ifaces, err := net.Interfaces()
	if err != nil {
		return zero, err
	}
	for _, iface := range ifaces {
		addrs, err := iface.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if ok && ipn.IP.Equal(localIP) && len(iface.HardwareAddr) == 6 {
				copy(zero[:], iface.HardwareAddr)
				return zero, nil
			}
		}
	}
	return zero, fmt.Errorf("tplink-easysmart: cannot determine the MAC of the interface for %s; set option host_mac", localIP)
}

// subnetBroadcast returns the directed broadcast address of the host
// interface that routes to the switch: the utility sends every request to
// unicast, the subnet broadcast and 255.255.255.255.
func subnetBroadcast(addr *net.UDPAddr) *net.UDPAddr {
	conn, err := net.DialUDP("udp4", nil, addr)
	if err != nil {
		return nil
	}
	defer conn.Close()
	localIP := conn.LocalAddr().(*net.UDPAddr).IP.To4()
	if localIP == nil {
		return nil
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	for _, a := range addrs {
		n, ok := a.(*net.IPNet)
		if !ok || !n.IP.Equal(localIP) || len(n.Mask) != 4 {
			continue
		}
		b := make(net.IP, 4)
		for i := 0; i < 4; i++ {
			b[i] = localIP[i] | ^n.Mask[i]
		}
		return &net.UDPAddr{IP: b, Port: udpSwitchPort}
	}
	return nil
}
