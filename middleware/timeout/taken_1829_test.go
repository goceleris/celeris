package timeout_test

import (
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/takentest"
	"github.com/goceleris/celeris/middleware/timeout"
)

func takenVariants() []takentest.Variant {
	return []takentest.Variant{
		{Name: "cooperative", Unbuffered: true, New: func() celeris.HandlerFunc {
			return timeout.New(timeout.Config{Timeout: 20 * time.Second})
		}},
		// The session outlives the deadline: a default timeout is 5 s.
		{Name: "cooperative, past the deadline", Unbuffered: true, Outlive: 150 * time.Millisecond, New: func() celeris.HandlerFunc {
			return timeout.New(timeout.Config{Timeout: 50 * time.Millisecond})
		}},
		{Name: "preemptive", New: func() celeris.HandlerFunc {
			return timeout.New(timeout.Config{Timeout: 20 * time.Second, Preemptive: true})
		}},
		// The handler returns after the deadline: the other branch.
		{Name: "preemptive, past the deadline", Outlive: 150 * time.Millisecond, New: func() celeris.HandlerFunc {
			return timeout.New(timeout.Config{Timeout: 50 * time.Millisecond, Preemptive: true})
		}},
	}
}

func TestTakenRequestIsNotFlushed(t *testing.T) {
	takentest.NotFlushed(t, "GET", takenVariants()...)
}

func TestAnsweredThenDetachedIsStillReported(t *testing.T) {
	takentest.StillReported(t, "GET", takenVariants()...)
}
