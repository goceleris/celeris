package idempotency_test

import (
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/takentest"
	"github.com/goceleris/celeris/middleware/idempotency"
)

func takenVariants() []takentest.Variant {
	return []takentest.Variant{
		{Name: "idempotency", New: func() celeris.HandlerFunc {
			return idempotency.New(idempotency.Config{Store: idempotency.NewMemoryStore()})
		}},
	}
}

func TestTakenRequestIsNotFlushed(t *testing.T) {
	takentest.NotFlushed(t, "POST", takenVariants()...)
}

func TestAnsweredThenDetachedIsStillReported(t *testing.T) {
	takentest.StillReported(t, "POST", takenVariants()...)
}
