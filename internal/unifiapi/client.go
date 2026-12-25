// Package unifiapi is the small slice of the controller's REST API the bridge
// uses for things the inform protocol cannot express: the device's display
// name and per-port names, which live in the controller's configuration.
//
// Two authentications exist. UniFi OS (UDM, Cloud Key, a hosted console) takes
// an API key in X-API-KEY, through its proxy prefix /proxy/network. A
// standalone UniFi Network Application — the lscr.io container, which has no
// console API and no key store at all — takes a session: POST /api/login for a
// cookie, then plain /api paths with no prefix. A client with a username and
// password uses the second; otherwise it sends the key.
package unifiapi

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Client talks to one controller and site.
type Client struct {
	BaseURL string // https://unifi.example.net
	APIKey  string
	Site    string
	// PowerPath marks a device the controller handles on its power path
	// (inform type "usp", the UPS 2U Pro): its record takes a name and
	// outlet_overrides but rejects any update carrying port_overrides with
	// api.err.Invalid (2026-09-26), so Provision names the device only.
	PowerPath bool
	// Username and Password log in for a session cookie on a standalone
	// controller, which issues no API keys. Set them and APIKey is unused;
	// leave them empty to authenticate with the key.
	Username string
	Password string
	http     *http.Client

	mu     sync.Mutex
	cookie string
	// lastForget is the answer to the last Forget taken (forget.go).
	lastForget ForgetAnswer
}

// standalone reports whether the client logs in for a session rather than
// sending an API key, which also decides the path prefix: only the UniFi OS
// proxy needs /proxy/network.
func (c *Client) standalone() bool { return c.Username != "" }

// basePath is the prefix in front of /api/...: /proxy/network on UniFi OS,
// nothing on a standalone controller.
func (c *Client) basePath() string {
	if c.standalone() {
		return ""
	}
	return "/proxy/network"
}

// New builds a client. insecure skips TLS verification (self-signed).
func New(baseURL, apiKey, site string, insecure bool) *Client {
	c := newClient(baseURL, site, insecure)
	c.APIKey = apiKey
	return c
}

// NewSession builds a client for a standalone controller, which issues no
// API keys: it logs in with user and password and sends the session cookie
// on plain /api paths (no /proxy/network prefix).
func NewSession(baseURL, user, pass, site string, insecure bool) *Client {
	c := newClient(baseURL, site, insecure)
	c.Username, c.Password = user, pass
	return c
}

func newClient(baseURL, site string, insecure bool) *Client {
	if site == "" {
		site = "default"
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: insecure} //nolint:gosec // controller self-signed cert
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), Site: site, http: &http.Client{Transport: tr, Timeout: 20 * time.Second}}
}

// Device is the subset of a stat/device record the bridge reads.
type Device struct {
	ID            string           `json:"_id"`
	MAC           string           `json:"mac"`
	Name          string           `json:"name"`
	Model         string           `json:"model"`
	PortOverrides []map[string]any `json:"port_overrides"`
	// OOBPortConfig is what the controller stores for models whose real
	// hardware has an out-of-band management port (the ECS Core): it plants
	// [{"enabled": true}] on adoption and then rejects every update of the
	// record with api.err.OobPortNotSupported because the device claims no
	// such port. Updates must send it back empty.
	OOBPortConfig []map[string]any `json:"oob_port_config"`
	// OutletOverrides is the controller's per-outlet configuration for a
	// power device (relay_state, name), the outlet counterpart of
	// PortOverrides; replaced wholesale on update, like PortOverrides.
	OutletOverrides []map[string]any `json:"outlet_overrides"`
	PortTable       []struct {
		PortIdx int    `json:"port_idx"`
		Name    string `json:"name"`
	} `json:"port_table"`
}

func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rdr = bytes.NewReader(b)
	}
	// A standalone controller wants a session cookie; logging in is one
	// extra round trip, done once and repeated only when the session
	// expires (401).
	login := c.standalone()
	if login {
		defer c.mu.Unlock()
		c.mu.Lock()
		if c.cookie == "" {
			if err := c.login(ctx); err != nil {
				return err
			}
		}
	}
	resp, raw, err := c.send(ctx, method, path, rdr, body != nil)
	if err != nil {
		return err
	}
	if login && resp.StatusCode == http.StatusUnauthorized {
		resp.Body.Close()
		c.cookie = ""
		if err := c.login(ctx); err != nil {
			return err
		}
		if rdr != nil {
			// The body was consumed by the first attempt.
			b, err := json.Marshal(body)
			if err != nil {
				return err
			}
			rdr = bytes.NewReader(b)
		}
		if resp, raw, err = c.send(ctx, method, path, rdr, body != nil); err != nil {
			return err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: HTTP %d: %.200s", method, path, resp.StatusCode, raw)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// send issues one request with whatever authentication the client has: an
// API key, or the session cookie obtained from login.
func (c *Client) send(ctx context.Context, method, path string, rdr io.Reader, hasBody bool) (*http.Response, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rdr)
	if err != nil {
		return nil, nil, err
	}
	if c.standalone() {
		if c.cookie != "" {
			req.Header.Set("Cookie", c.cookie)
		}
	} else {
		req.Header.Set("X-API-KEY", c.APIKey)
	}
	req.Header.Set("Accept", "application/json")
	if hasBody {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, err
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return resp, raw, nil
}

// login takes a session cookie from a standalone controller (POST
// /api/login). The controller answers 200 with Set-Cookie on success and
// api.err.Invalid on a wrong user or password.
func (c *Client) login(ctx context.Context) error {
	body, err := json.Marshal(map[string]string{"username": c.Username, "password": c.Password})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+"/api/login", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("POST /api/login: HTTP %d: %.200s", resp.StatusCode, raw)
	}
	var parts []string
	for _, ck := range resp.Cookies() {
		if ck.Name != "" && ck.Value != "" {
			parts = append(parts, ck.Name+"="+ck.Value)
		}
	}
	if len(parts) == 0 {
		return fmt.Errorf("POST /api/login: no session cookie in the answer")
	}
	c.cookie = strings.Join(parts, "; ")
	return nil
}

// DeviceByMAC finds the site's device with mac (lower-case colon form).
func (c *Client) DeviceByMAC(ctx context.Context, mac string) (*Device, error) {
	var r struct {
		Data []Device `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, c.basePath()+"/api/s/"+c.Site+"/stat/device", nil, &r); err != nil {
		return nil, err
	}
	for i := range r.Data {
		if strings.EqualFold(r.Data[i].MAC, mac) {
			return &r.Data[i], nil
		}
	}
	return nil, fmt.Errorf("device %s not found on site %s", mac, c.Site)
}

// ErrPending: the controller lists the device without a record id, which is
// how it lists a device that is pending adoption (seen live 2026-11-16: a
// lane switch whose state file said adopted while the controller had
// forgotten it). There is no record to write to, and asking again changes
// nothing until the device is adopted.
var ErrPending = errors.New("the controller lists this device as pending (no record id): nothing written")

// UpdateDevice PUTs fields onto the device record (rest/device/<id>); the
// controller merges top-level fields but replaces port_overrides wholesale,
// so callers pass the complete list. A device with no record id is not
// written at all (ErrPending): the PUT would go to rest/device/ and be
// answered api.err.IdRequired.
func (c *Client) UpdateDevice(ctx context.Context, id string, fields map[string]any) error {
	if id == "" {
		return ErrPending
	}
	return c.do(ctx, http.MethodPut, c.basePath()+"/api/s/"+c.Site+"/rest/device/"+id, fields, nil)
}
