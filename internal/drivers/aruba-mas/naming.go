package arubamas

import (
	"fmt"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// The Namer on *device gives a port the operator's own `description` and
// nothing else: on an Aruba MAS switch an undescribed port answers
// "Interface is GE0/0/7", the generated interface name, and the controller is
// better off keeping its own generic label ("Port 8") than being told the
// vendor's port name twice. The default namer returns the interface name in
// that case, which is how ports 8, 10, 14–21, 23, 27 and 28 came to be
// labelled "GE0/0/N" on 2026-12-24.

func (d *device) DeviceName(sys devicemodel.System) string {
	return devicemodel.DefaultNamer{}.DeviceName(sys)
}

func (d *device) DefaultDeviceNames(sys devicemodel.System) []string {
	return devicemodel.DefaultNamer{}.DefaultDeviceNames(sys)
}

func (d *device) PortName(p devicemodel.Port) string {
	if p.Description != "" {
		return p.Description
	}
	return fmt.Sprintf("Port %d", p.Index)
}

// DefaultPortNames keeps the controller's generic label in the set the
// provisioner may overwrite, and also the vendor interface name an earlier
// build wrote there, so this fix can replace it.
func (d *device) DefaultPortNames(p devicemodel.Port) []string {
	out := devicemodel.DefaultNamer{}.DefaultPortNames(p)
	out = append(out, fmt.Sprintf("Port %d", p.Index), p.IfName)
	// A description this driver rewrote from LLDP: the controller's override
	// still holds the old text, and it is the bridge's to replace, not the
	// operator's to keep.
	if old, ok := d.c.replacedDescription(p.Index); ok && old != "" {
		out = append(out, old)
	}
	return out
}
