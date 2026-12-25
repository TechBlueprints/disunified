package arubamas

import (
	"context"
	"fmt"
	"log"
	"net"
	"strings"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// Driver is the ArubaOS Mobility Access Switch driver: a read-only CLI
// driver for an S2500 (and other MAS units on ArubaOS 7.4), verified against
// ArubaOS 7.4.1.10.
//
// Config: SSH = user@host[:port], Password = the login password (the same
// one `enable` asks for). ArubaOS 7 accepts password authentication only and
// offers no exec channel, so the transport is a pty shell. Options:
//
//	known_hosts   the file the switch's host key is verified against
//	              (default ~/.ssh/known_hosts; seed it with
//	              ssh-keyscan -t rsa <switch>).
//	descriptions  "off" leaves every port's description as the switch's
//	              configuration has it; anything else (the default) keeps
//	              each description in step with the port's LLDP neighbour
//	              (see desc.go).
//
// The uplink is the config file's own `uplink_port:` key, shared with every
// driver (cmd/disunified sets Identity.UplinkPort from it).
type Driver struct{}

func init() { devicemodel.RegisterDriver(Driver{}) }

func (Driver) Name() string { return "aruba-mas" }

func (Driver) Describe() string {
	return "ArubaOS Mobility Access Switch (S2500) over the CLI: password SSH, read-only; verified on ArubaOS 7.4.1.10"
}

// Open dials the switch and runs one poll, so a bad password or a missing
// command fails here rather than on the first inform.
func (Driver) Open(ctx context.Context, cfg devicemodel.DriverConfig) (devicemodel.Device, error) {
	user, host, ok := strings.Cut(cfg.SSH, "@")
	if !ok || user == "" || host == "" {
		return nil, fmt.Errorf("aruba-mas: ssh must be user@host[:port], got %q", cfg.SSH)
	}
	if _, _, err := net.SplitHostPort(host); err != nil {
		host = net.JoinHostPort(host, "22")
	}
	if cfg.Password == "" {
		return nil, fmt.Errorf("aruba-mas: password is required (ArubaOS 7 accepts no other auth)")
	}
	ssh, err := Dial(ctx, host, user, cfg.Password, 30*time.Second, cfg.Options["known_hosts"])
	if err != nil {
		return nil, err
	}
	describe := strings.TrimSpace(cfg.Options["descriptions"]) != "off"
	c := &collector{tr: ssh, Log: log.Default(), Describe: describe}
	snap, err := c.Collect(ctx)
	if err != nil {
		ssh.Close()
		return nil, fmt.Errorf("aruba-mas startup: %w", err)
	}
	return &device{c: c, first: snap}, nil
}

// device keeps the first snapshot Start hands back so the poll it already
// paid for is not repeated.
type device struct {
	c     *collector
	first *devicemodel.Snapshot
}

func (d *device) Collect(ctx context.Context) (*devicemodel.Snapshot, error) {
	if d.first != nil {
		s := d.first
		d.first = nil
		return s, nil
	}
	return d.c.Collect(ctx)
}

func (d *device) Start(ctx context.Context) (*devicemodel.Snapshot, error) { return d.Collect(ctx) }

func (d *device) Close() error { return d.c.tr.Close() }

// FixtureDevice opens the driver's collector on captured output, for tests
// that hold the real assembler to real CLI text.
func FixtureDevice(dir string) devicemodel.Device {
	return &device{c: &collector{tr: NewFixtureTransport(dir)}}
}
