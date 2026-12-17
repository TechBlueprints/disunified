package informloop

import (
	"testing"
	"time"
)

func TestIntervalWorthLogging(t *testing.T) {
	s := time.Second
	cases := []struct {
		logged, next time.Duration
		want         bool
	}{
		{0, 75 * s, true},       // the first interval
		{75 * s, 65 * s, false}, // the controller's own band
		{65 * s, 80 * s, false}, // ditto, the other way
		{75 * s, 10 * s, true},  // a start-up cadence
		{10 * s, 75 * s, true},  // back from it
		{60 * s, 90 * s, true},  // exactly 1.5x
		{90 * s, 60 * s, true},  // exactly 1/1.5
		{60 * s, 89 * s, false},
	}
	for _, c := range cases {
		if got := intervalWorthLogging(c.logged, c.next); got != c.want {
			t.Errorf("intervalWorthLogging(%s, %s) = %v, want %v", c.logged, c.next, got, c.want)
		}
	}
}
