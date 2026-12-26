package celeris

import (
	"testing"
	"time"
)

// ---- from export_adaptive_clock_test.go ----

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

// ---- from export_gap_release_1598_test.go ----

// ReleasedForTest1598 is Context.released for the gap tests of celeris#1598 in
// package celeris_test (context_gap_wait_release_1598_linux_norace_test.go). It
// reads the Context's stream pointer and nothing behind it.
func ReleasedForTest1598(c *Context) bool { return c.released() }
