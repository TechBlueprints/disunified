package atomicfile

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteReplacesWhole(t *testing.T) {
	p := filepath.Join(t.TempDir(), "device.json")
	for _, want := range []string{"a longer first content\n", "short\n"} {
		if err := Write(p, []byte(want), 0o600); err != nil {
			t.Fatal(err)
		}
		if b, err := os.ReadFile(p); err != nil || string(b) != want {
			t.Fatalf("read back %q, %v", b, err)
		}
	}
	if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, %v", fi.Mode(), err)
	}
	if _, err := os.Stat(p + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("temporary file left behind: %v", err)
	}
}

// A write that cannot be made leaves the old file as it was.
func TestWriteFailureKeepsTheOldFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "device.json")
	if err := Write(p, []byte("old\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(p+".tmp", 0o700); err != nil { // the temporary name is taken
		t.Fatal(err)
	}
	if err := Write(p, []byte("new\n"), 0o600); err == nil {
		t.Fatal("write reported success")
	}
	if b, _ := os.ReadFile(p); string(b) != "old\n" {
		t.Errorf("content %q", b)
	}
}
