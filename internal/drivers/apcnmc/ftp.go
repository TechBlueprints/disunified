package apcnmc

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"time"

	"github.com/jlaffaye/ftp"
)

// FTP carries a card's config.ini, for the drivers of the cards that take
// their configuration that way. Host is an address or a name, port 21.
type FTP struct {
	Host, User, Password string
	Timeout              time.Duration // the connect
}

// ftpBudget bounds a transfer whose context has no deadline of its own.
const ftpBudget = 60 * time.Second

// dial connects with one deadline on every connection of the session, the
// data connections included: the library's own timeout covers the connect
// alone, and a card that then goes silent would hold the device's loop.
func (f FTP) dial(ctx context.Context) (*ftp.ServerConn, error) {
	return f.dialAddr(ctx, net.JoinHostPort(f.Host, "21"))
}

func (f FTP) dialAddr(ctx context.Context, addr string) (*ftp.ServerConn, error) {
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(ftpBudget)
	}
	c, err := ftp.Dial(addr, ftp.DialWithDialFunc(func(network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{Timeout: f.Timeout, Deadline: deadline}).DialContext(ctx, network, address)
		if err != nil {
			return nil, err
		}
		if err := conn.SetDeadline(deadline); err != nil {
			_ = conn.Close()
			return nil, err
		}
		return conn, nil
	}))
	if err != nil {
		return nil, fmt.Errorf("ftp dial %s: %w", f.Host, err)
	}
	if err := c.Login(f.User, f.Password); err != nil {
		_ = c.Quit()
		return nil, fmt.Errorf("ftp login: %w", err)
	}
	return c, nil
}

// Put uploads body as the card's config.ini.
func (f FTP) Put(ctx context.Context, body []byte) error {
	c, err := f.dial(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = c.Quit() }()
	if err := c.Stor("config.ini", bytes.NewReader(body)); err != nil {
		return fmt.Errorf("ftp store config.ini: %w", err)
	}
	return nil
}

// Get downloads the card's config.ini.
func (f FTP) Get(ctx context.Context) ([]byte, error) {
	c, err := f.dial(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Quit() }()
	r, err := c.Retr("config.ini")
	if err != nil {
		return nil, fmt.Errorf("ftp retrieve config.ini: %w", err)
	}
	defer r.Close()
	return io.ReadAll(r)
}
