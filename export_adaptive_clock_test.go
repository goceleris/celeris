package celeris

import (
	"testing"
	"time"
)

// StepAdaptiveClock freezes the router's promotion clock for the rest of t
// (stubNowNano) and returns a function that steps it forward. It is the
// test-only door of the tests in package celeris_test, which cannot see
// nowNano, to cross adaptivePromoteTTL without sleeping it.
func StepAdaptiveClock(t *testing.T) (step func(d time.Duration)) {
	t.Helper()
	now := stubNowNano(t)
	now.Store(1_000_000_000_000)
	return func(d time.Duration) { now.Add(int64(d)) }
}
