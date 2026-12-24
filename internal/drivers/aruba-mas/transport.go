// Package arubamas presents an ArubaOS (Mobility Access Switch) Ethernet
// switch — written against ArubaOS 7.4.1.10 on an Aruba S2500-24P — as a
// switch the UniFi controller can manage.
//
// The device offers SNMP and a CLI; the CLI is the transport, because SNMP on
// this build is missing the tables a switch view needs (no dot1qPvid, an LLDP
// remote table truncated to five characters, no per-port PoE, optics, STP or
// temperature). Everything is read with `show` commands over one pty shell
// per poll; fixtures in docs/fixtures/aruba-mas-7.4.1. See
// docs/drivers/aruba-mas.md.
//
// The driver is read-only: it reports, and never writes. ArubaOS 7 has no
// per-port VLAN command (a port's VLAN comes from a switching-profile bound to
// the interface), so a controller-initiated VLAN change would need a profile
// created, bound and later garbage-collected per port. The collector therefore
// claims no Capabilities and the device is configured with control.ports: off.
package arubamas

import "context"

// Transport runs ArubaOS show commands and returns each command's plain-text
// output in order. Implementations must fail the whole batch when any command
// errors: ArubaOS answers `% Invalid input detected` for a command it lacks,
// and a collector that reported zeros for such a command would be worse than
// one that refuses to start.
type Transport interface {
	Run(ctx context.Context, cmds []string) ([]string, error)
	Close() error
}
