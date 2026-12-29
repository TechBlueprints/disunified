package unifiapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The API key can change everything on the site: a redirect does not carry
// it to another host.
func TestKeyDoesNotFollowARedirect(t *testing.T) {
	asked := false
	other := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = true
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer other.Close()
	first := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+r.URL.Path, http.StatusFound)
	}))
	defer first.Close()
	_, err := New(first.URL, "test-key", "default", true).DeviceByMAC(context.Background(), "02:00:00:00:00:02")
	if err == nil || asked {
		t.Errorf("redirect followed: err=%v, the other host was asked: %v", err, asked)
	}
}
