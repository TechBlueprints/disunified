package apcnmc

import (
	"context"
	"net"
	"testing"
	"time"
)

// A card that accepts the connection and then says nothing costs the
// context's time, not the device's loop.
func TestSilentFTPEndsWithItsContext(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			if _, err := l.Accept(); err != nil {
				return
			}
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := FTP{Host: "127.0.0.1", Timeout: time.Second}.dialAddr(ctx, l.Addr().String())
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Error("a silent server logged in")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("still waiting 5 s after the context ended")
	}
}
