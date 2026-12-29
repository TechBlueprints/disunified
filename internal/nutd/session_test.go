package nutd

import (
	"testing"
	"time"

	"github.com/TechBlueprints/disunified/internal/devicemodel"
	"github.com/TechBlueprints/disunified/internal/unificfg"
)

// A reading kept from before the UPS stopped answering must not be served as
// if it were current: a client would sleep through the power failure.
func TestStaleReadingIsRefused(t *testing.T) {
	old := func() *devicemodel.Snapshot {
		s := snapshot()
		s.TakenAt = time.Now().Add(-maxAge - time.Minute)
		return s
	}
	_, r, send := start(t, old, unificfg.NUTServer{Enabled: true, ID: "ups"})
	for _, cmd := range []string{"GET VAR ups ups.status", "LIST VAR ups"} {
		send(cmd)
		if got := line(t, r); got != "ERR DATA-STALE" {
			t.Errorf("%s with an old reading: %s", cmd, got)
		}
	}
	send("LIST UPS") // the name is not a reading
	if got := line(t, r); got != "BEGIN LIST UPS" {
		t.Errorf("LIST UPS: %s", got)
	}
}

// Switching the server off, or changing its login, ends the open sessions.
func TestSessionsEndWithTheServer(t *testing.T) {
	spec := unificfg.NUTServer{Enabled: true, ID: "ups", CredentialRequired: true, Username: "u", Password: "old1"}
	for name, next := range map[string]*unificfg.NUTServer{
		"off":          nil,
		"new password": {Enabled: true, ID: "ups", CredentialRequired: true, Username: "u", Password: "new1"},
	} {
		t.Run(name, func(t *testing.T) {
			s, r, send := start(t, snapshot, spec)
			for _, cmd := range []string{"USERNAME u", "PASSWORD old1", "LOGIN ups"} {
				send(cmd)
				if got := line(t, r); got != "OK" {
					t.Fatalf("%s: %s", cmd, got)
				}
			}
			if next != nil {
				next.Port = freePort(t)
			}
			if err := s.ApplyNUT(next); err != nil {
				t.Fatal(err)
			}
			if got, err := r.ReadString('\n'); err == nil {
				t.Errorf("the session of the old settings still answers: %q", got)
			}
			for deadline := time.Now().Add(5 * time.Second); len(s.Clients()) > 0; time.Sleep(10 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("clients still reported: %v", s.Clients())
				}
			}
		})
	}
}
