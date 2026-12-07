package postgres

import (
	"testing"
	"time"
)

// TestHealthCheckPeriod pins what WithHealthCheck's godoc says: zero (the value
// when the option is not given) is the default of 30 s, a negative value is kept
// (and disables the sweep; TestPoolNoHealthLoopForNonPositiveInterval in
// driver/internal/async pins that), and a positive value is used as given.
func TestHealthCheckPeriod(t *testing.T) {
	if defaultHealthCheckPeriod != 30*time.Second {
		t.Fatalf("defaultHealthCheckPeriod = %v, the godoc says 30 s", defaultHealthCheckPeriod)
	}
	for _, c := range []struct{ in, want time.Duration }{
		{0, 30 * time.Second},
		{-1, -1},
		{-time.Second, -time.Second},
		{5 * time.Second, 5 * time.Second},
	} {
		if got := healthCheckPeriod(c.in); got != c.want {
			t.Errorf("healthCheckPeriod(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}
