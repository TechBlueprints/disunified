package unifiapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
)

// arubaNamer names an undescribed port "Port N", as the Aruba driver does.
type arubaNamer struct{ devicemodel.DefaultNamer }

func (arubaNamer) PortName(p devicemodel.Port) string {
	if p.Description != "" {
		return p.Description
	}
	return "Port " + strconv.Itoa(p.Index)
}

func (arubaNamer) DefaultPortNames(p devicemodel.Port) []string {
	return []string{"Port " + strconv.Itoa(p.Index), p.IfName}
}

// A port whose reported name already equals the name the namer wants still
// needs its override written: the controller draws port_overrides[].name,
// and its stored record keeps no port_table name at all. Reading the skip
// off the reported name left such a port blank forever — the provisioner
// saw "Port 8" wanted and "Port 8" reported and wrote nothing (live,
// 2026-12-24 on the Aruba: clearing 13 such names made them blank and no
// restart put them back). An operator's own override name is still kept.
func TestProvisionNamesWritesAnOverrideTheControllerLacks(t *testing.T) {
	put := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/login":
			http.SetCookie(w, &http.Cookie{Name: "unifises", Value: "s"})
			io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/s/default/stat/device":
			io.WriteString(w, `{"meta":{"rc":"ok"},"data":[{
				"_id":"d1","mac":"02:00:00:00:00:01","name":"Nettles","model":"USWED72",
				"port_table":[{"port_idx":1,"name":"Port 1"},{"port_idx":2,"name":"Port 2"}],
				"port_overrides":[{"port_idx":2,"name":"Uplink to opnsense"}]}]}`)
		case r.Method == http.MethodPut && r.URL.Path == "/api/s/default/rest/device/d1":
			var body map[string]any
			raw, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("update body: %v", err)
			}
			put <- body
			io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	snap := &devicemodel.Snapshot{Ports: []devicemodel.Port{
		{Index: 1, IfName: "GE0/0/0", Present: true},
		{Index: 2, IfName: "GE0/0/1", Present: true, Description: "Uplink to opnsense"},
	}}
	c := NewSession(srv.URL, "u", "p", "default", false)
	res, err := c.Provision(context.Background(), "02:00:00:00:00:01", snap,
		arubaNamer{}, nil, func(idx int, name string) bool {
			return name == fmt.Sprintf("Port %d", idx) || name == fmt.Sprintf("GE0/0/%d", idx-1)
		}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.RenamedPorts != 1 {
		t.Errorf("RenamedPorts = %d, want 1 (the port with no override name; the operator's is kept)", res.RenamedPorts)
	}
	var body map[string]any
	select {
	case body = <-put:
	default:
		t.Fatal("no update was sent: the port that needed an override name was skipped")
	}
	list, ok := body["port_overrides"].([]any)
	if !ok {
		t.Fatalf("update carried no port_overrides: %v", body)
	}
	got := map[int]string{}
	for _, raw := range list {
		o := raw.(map[string]any)
		if n, ok := o["name"].(string); ok {
			got[int(o["port_idx"].(float64))] = n
		}
	}
	if got[1] != "Port 1" {
		t.Errorf("port 1 override = %q, want Port 1", got[1])
	}
	if got[2] != "Uplink to opnsense" {
		t.Errorf("port 2 override = %q, want the operator's name kept", got[2])
	}
}

// Provisioning twice in a row must be a no-op the second time.
func TestProvisionNamesIsIdempotent(t *testing.T) {
	var gets, puts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/login":
			http.SetCookie(w, &http.Cookie{Name: "unifises", Value: "s"})
			io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/s/default/stat/device":
			gets++
			if puts == 0 {
				io.WriteString(w, `{"meta":{"rc":"ok"},"data":[{
					"_id":"d1","mac":"02:00:00:00:00:01","name":"Nettles","model":"USWED72",
					"port_table":[{"port_idx":1,"name":"Port 1"}],"port_overrides":[]}]}`)
			} else {
				io.WriteString(w, `{"meta":{"rc":"ok"},"data":[{
					"_id":"d1","mac":"02:00:00:00:00:01","name":"Nettles","model":"USWED72",
					"port_table":[{"port_idx":1,"name":"Port 1"}],
					"port_overrides":[{"port_idx":1,"name":"Port 1"}]}]}`)
			}
		case r.Method == http.MethodPut && r.URL.Path == "/api/s/default/rest/device/d1":
			puts++
			io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	snap := &devicemodel.Snapshot{Ports: []devicemodel.Port{{Index: 1, IfName: "GE0/0/0", Present: true}}}
	c := NewSession(srv.URL, "u", "p", "default", false)
	def := func(idx int, name string) bool { return name == fmt.Sprintf("Port %d", idx) }
	for i := 0; i < 2; i++ {
		if _, err := c.Provision(context.Background(), "02:00:00:00:00:01", snap, arubaNamer{}, nil, def, false); err != nil {
			t.Fatal(err)
		}
	}
	if puts != 1 {
		t.Errorf("puts = %d, want 1 (the second provision has nothing to write)", puts)
	}
	if gets != 2 {
		t.Errorf("gets = %d, want 2", gets)
	}
}

// A port whose description the driver rewrote from LLDP: the controller's
// override still holds the old text. Because the driver offers that old text
// as one of the port's default names, the provisioner replaces it instead of
// mistaking it for an operator's label and leaving the UI on the stale name.
func TestProvisionReplacesARewrittenDescription(t *testing.T) {
	put := make(chan map[string]any, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/login":
			http.SetCookie(w, &http.Cookie{Name: "unifises", Value: "s"})
			io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/s/default/stat/device":
			io.WriteString(w, `{"meta":{"rc":"ok"},"data":[{
				"_id":"d1","mac":"02:00:00:00:00:01","name":"nettles","model":"USWED72",
				"port_table":[{"port_idx":27,"name":"host-29"}],
				"port_overrides":[{"port_idx":27,"name":"host-23"}]}]}`)
		case r.Method == http.MethodPut && r.URL.Path == "/api/s/default/rest/device/d1":
			var body map[string]any
			json.NewDecoder(r.Body).Decode(&body)
			put <- body
			io.WriteString(w, `{"meta":{"rc":"ok"},"data":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// The driver rewrote port 27's description host-23 -> host-29, so host-23
	// is the bridge's own text, not the operator's.
	snap := &devicemodel.Snapshot{System: devicemodel.System{Model: "ArubaS2500-24P"}, Ports: []devicemodel.Port{
		{Index: 27, IfName: "GE0/1/2", Present: true, Description: "host-29"},
	}}
	c := NewSession(srv.URL, "u", "p", "default", false)
	res, err := c.Provision(context.Background(), "02:00:00:00:00:01", snap,
		arubaNamer{}, nil, func(idx int, name string) bool {
			return name == "host-23" || name == "Port 27"
		}, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.RenamedPorts != 1 {
		t.Fatalf("RenamedPorts = %d, want 1", res.RenamedPorts)
	}
	body := <-put
	for _, raw := range body["port_overrides"].([]any) {
		o := raw.(map[string]any)
		if int(o["port_idx"].(float64)) == 27 && o["name"] != "host-29" {
			t.Errorf("port 27 override = %q, want host-29", o["name"])
		}
	}
}
