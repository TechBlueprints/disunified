// Package unifiapi is the small slice of the controller's REST API the bridge
// uses for things the inform protocol cannot express: the device's display
// name and per-port names, which live in the controller's configuration.
// Authenticated with a UniFi API key (X-API-KEY), the same one home-setup
// scripts use; works through the UniFi OS proxy (/proxy/network/...).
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
	http      *http.Client
	// lastForget is the answer to the last Forget taken (forget.go).
	lastForget ForgetAnswer
}

// New builds a client. insecure skips TLS verification (self-signed).
func New(baseURL, apiKey, site string, insecure bool) *Client {
	if site == "" {
		site = "default"
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: insecure} //nolint:gosec // controller self-signed cert
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), APIKey: apiKey, Site: site, http: &http.Client{Transport: tr, Timeout: 20 * time.Second, CheckRedirect: sameHost}}
}

// sameHost refuses a redirect to another host: Go would send the API key
// along with it, and the key can change everything on the site.
func sameHost(req *http.Request, via []*http.Request) error {
	if req.URL.Host != via[0].URL.Host || req.URL.Scheme != via[0].URL.Scheme {
		return fmt.Errorf("refusing to follow a redirect from %s to %s://%s with the API key", via[0].URL.Host, req.URL.Scheme, req.URL.Host)
	}
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	return nil
}

// maxResponse bounds an answer of the controller's; a site's whole device
// list is a few MB.
const maxResponse = 64 << 20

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
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, rdr)
	if err != nil {
		return err
	}
	req.Header.Set("X-API-KEY", c.APIKey)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err == nil && len(raw) > maxResponse {
		err = fmt.Errorf("answer longer than %d bytes", maxResponse)
	}
	if err != nil {
		return fmt.Errorf("%s %s: HTTP %d: %w", method, path, resp.StatusCode, err)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("%s %s: HTTP %d: %.200s", method, path, resp.StatusCode, raw)
	}
	if out != nil {
		return json.Unmarshal(raw, out)
	}
	return nil
}

// DeviceByMAC finds the site's device with mac (lower-case colon form).
func (c *Client) DeviceByMAC(ctx context.Context, mac string) (*Device, error) {
	var r struct {
		Data []Device `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/proxy/network/api/s/"+c.Site+"/stat/device", nil, &r); err != nil {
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
	return c.do(ctx, http.MethodPut, "/proxy/network/api/s/"+c.Site+"/rest/device/"+id, fields, nil)
}
