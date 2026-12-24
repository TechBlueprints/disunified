package unifiapi

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A standalone controller (the lscr.io Network Application) issues no API
// keys: it takes POST /api/login for a session cookie, then serves plain
// /api paths. The client must log in once, send the cookie, and never
// prefix /proxy/network, which that controller answers 404.
func TestSessionLoginOnStandaloneController(t *testing.T) {
	var logins, gets atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/login":
			logins.Add(1)
			var creds map[string]string
			raw, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(raw, &creds); err != nil {
				t.Errorf("login body: %v", err)
			}
			if creds["username"] != "admin" || creds["password"] != "hunter2" {
				t.Errorf("login got %v", creds)
			}
			http.SetCookie(w, &http.Cookie{Name: "unifises", Value: "s3cret"})
			w.Write([]byte(`{"meta":{"rc":"ok"},"data":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/s/default/stat/device":
			gets.Add(1)
			if c, err := r.Cookie("unifises"); err != nil || c.Value != "s3cret" {
				t.Errorf("stat/device cookie = %v, %v", c, err)
			}
			if r.Header.Get("X-API-KEY") != "" {
				t.Errorf("a session client must not send X-API-KEY")
			}
			w.Write([]byte(`{"meta":{"rc":"ok"},"data":[{"_id":"d1","mac":"02:00:00:00:00:01","name":"SW"}]}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewSession(srv.URL, "admin", "hunter2", "default", false)
	dev, err := c.DeviceByMAC(context.Background(), "02:00:00:00:00:01")
	if err != nil {
		t.Fatal(err)
	}
	if dev.Name != "SW" {
		t.Errorf("name = %q", dev.Name)
	}
	// A second call reuses the session: one login, two reads.
	if _, err := c.DeviceByMAC(context.Background(), "02:00:00:00:00:01"); err != nil {
		t.Fatal(err)
	}
	if got := logins.Load(); got != 1 {
		t.Errorf("logins = %d, want 1 (the session is reused)", got)
	}
	if got := gets.Load(); got != 2 {
		t.Errorf("reads = %d, want 2", got)
	}
}

// An expired session answers 401; the client logs in again and repeats the
// request rather than failing the poll.
func TestSessionRenewsAfterExpiry(t *testing.T) {
	var logins atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/login":
			logins.Add(1)
			http.SetCookie(w, &http.Cookie{Name: "unifises", Value: "fresh"})
			w.Write([]byte(`{"meta":{"rc":"ok"},"data":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/s/default/stat/device":
			if c, err := r.Cookie("unifises"); err != nil || c.Value != "fresh" {
				w.WriteHeader(http.StatusUnauthorized)
				w.Write([]byte(`{"meta":{"rc":"error","msg":"api.err.LoginRequired"},"data":[]}`))
				return
			}
			w.Write([]byte(`{"meta":{"rc":"ok"},"data":[{"_id":"d1","mac":"02:00:00:00:00:01"}]}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	c := NewSession(srv.URL, "admin", "pw", "default", false)
	// A session the controller no longer honours: the read answers 401, and
	// the client logs in again and repeats it instead of failing the poll.
	c.cookie = "unifises=stale"
	if _, err := c.DeviceByMAC(context.Background(), "02:00:00:00:00:01"); err != nil {
		t.Fatal(err)
	}
	if got := logins.Load(); got != 1 {
		t.Errorf("logins = %d, want 1 (the 401 triggers one re-login)", got)
	}
}

// The API-key path keeps the UniFi OS proxy prefix; the session path drops
// it. A client built the old way must not change behaviour.
func TestAPIKeyClientKeepsProxyPrefix(t *testing.T) {
	var sawPath atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawPath.Store(r.URL.Path)
		if r.Header.Get("X-API-KEY") != "abc" {
			t.Errorf("X-API-KEY = %q", r.Header.Get("X-API-KEY"))
		}
		w.Write([]byte(`{"meta":{"rc":"ok"},"data":[]}`))
	}))
	defer srv.Close()

	c := New(srv.URL, "abc", "default", false)
	// "device not found" is the expected answer here; the path and the
	// header are what this test checks.
	_, _ = c.DeviceByMAC(context.Background(), "02:00:00:00:00:01")
	if got := sawPath.Load(); got != "/proxy/network/api/s/default/stat/device" {
		t.Errorf("path = %v", got)
	}
}
