package device

import (
	"math"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jamesbraid/unifi-emu/inform"
)

const guardKey = "0123456789abcdef0123456789abcdef"

func guardSession(t *testing.T, url string, store *Store) *Session {
	t.Helper()
	st, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	return NewSession(inform.Descriptor{MAC: "02:00:00:00:00:02", Model: "UDC48X6"}, url, st, store, time.Now())
}

// A key that is none is not stored: no inform could be built after it, not
// after a restart either.
func TestMalformedKeyIsNotTaken(t *testing.T) {
	for name, body := range map[string]string{
		"set-adopt": `{"_type":"cmd","cmd":"set-adopt","key":"not-a-key","uri":"http://192.0.2.1:8080/inform"}`,
		"mgmt_cfg":  `{"_type":"setparam","mgmt_cfg":"authkey=0123\ncfgversion=1\n"}`,
	} {
		t.Run(name, func(t *testing.T) {
			store := &Store{Path: filepath.Join(t.TempDir(), "device.json")}
			s := guardSession(t, "http://192.0.2.1:8080/inform", store)
			s.Apply(time.Now(), []byte(body))
			if _, err := s.EncodeInform(time.Now()); err != nil {
				t.Errorf("no inform can be built: %v", err)
			}
			if _, err := guardSession(t, "http://192.0.2.1:8080/inform", store).EncodeInform(time.Now()); err != nil {
				t.Errorf("no inform can be built after a restart: %v", err)
			}
		})
	}
}

// The operator's inform URL wins once it changes; the controller's own move
// (set-adopt) lasts until then, and until a Forget.
func TestConfiguredInformURL(t *testing.T) {
	const a, b, moved = "http://192.0.2.1:8080/inform", "http://192.0.2.200:8080/inform", "http://192.0.2.7:8080/inform"
	store := &Store{Path: filepath.Join(t.TempDir(), "device.json")}
	s := guardSession(t, a, store)
	s.Apply(time.Now(), []byte(`{"_type":"setparam","mgmt_cfg":"authkey=`+guardKey+`\ncfgversion=1\n"}`))
	if got := guardSession(t, b, store).InformURL(); got != b {
		t.Errorf("the operator moved the controller, the bridge informs %s", got)
	}
	s = guardSession(t, b, store)
	s.Apply(time.Now(), []byte(`{"_type":"cmd","cmd":"set-adopt","uri":"`+moved+`"}`))
	s = guardSession(t, b, store)
	if got := s.InformURL(); got != moved {
		t.Errorf("the controller moved the device, after a restart it informs %s", got)
	}
	s.Apply(time.Now(), []byte(`{"_type":"setdefault"}`))
	if got := s.InformURL(); got != b {
		t.Errorf("after a Forget it informs %s, want the configured one", got)
	}
}

// A state file from before the configured URL was recorded keeps its URL.
func TestOldStateFileKeepsItsInformURL(t *testing.T) {
	st := State{Adopted: true, Key: guardKey, InformURL: "http://192.0.2.7:8080/inform"}
	s := NewSession(inform.Descriptor{MAC: "02:00:00:00:00:02", Model: "UDC48X6"}, "http://192.0.2.1:8080/inform", st, nil, time.Now())
	if got := s.InformURL(); got != "http://192.0.2.7:8080/inform" {
		t.Errorf("informs %s", got)
	}
}

// A failed write of the state is tried again with the next reply, whether or
// not that one changes anything.
func TestFailedSaveIsRetried(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(dir, nil, 0o600); err != nil { // a file where the directory belongs
		t.Fatal(err)
	}
	store := &Store{Path: filepath.Join(dir, "device.json")}
	s := NewSession(inform.Descriptor{MAC: "02:00:00:00:00:02", Model: "UDC48X6"}, "http://192.0.2.1:8080/inform", State{}, store, time.Now())
	failed := false
	for _, e := range s.Apply(time.Now(), []byte(`{"_type":"setparam","mgmt_cfg":"authkey=`+guardKey+`\n"}`)) {
		failed = failed || e.Kind == EffectPersist
	}
	if !failed {
		t.Fatal("the failed write was not reported")
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	s.Apply(time.Now(), []byte(`{"_type":"noop","interval":10}`))
	if st, err := store.Load(); err != nil || st.Key != guardKey {
		t.Errorf("the key never reached the disk: %+v %v", st, err)
	}
}

func TestOpticReadingIsAlwaysANumber(t *testing.T) {
	for f, want := range map[float64]string{math.Inf(-1): "-40.00", math.Inf(1): "0.00", -2.345: "-2.35", -0.001: "0.00"} {
		if got := opticReading(f, 2); got != want {
			t.Errorf("opticReading(%v) = %q, want %q", f, got, want)
		}
	}
	if got := opticReading(math.NaN(), 2); got != "0.00" {
		t.Errorf("NaN: %q", got)
	}
}

// One sensor read as "nan" does not keep the whole inform from being written.
func TestAPayloadWithoutANumberIsStillSent(t *testing.T) {
	snap := testSnapshot()
	snap.System.CPUPercent = math.NaN()
	snap.System.TemperatureC = math.Inf(1)
	s := NewSession(testDesc(), "http://192.0.2.1:8080/inform", State{Key: "0123456789abcdef0123456789abcdef", Adopted: true}, nil, time.Now())
	s.SetSnapshot(snap)
	if m := payload(t, s); m["port_table"] == nil {
		t.Error("no port table")
	}
}
