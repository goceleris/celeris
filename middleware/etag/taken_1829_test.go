package etag_test

import (
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/takentest"
	"github.com/goceleris/celeris/middleware/etag"
)

func takenVariants() []takentest.Variant {
	return []takentest.Variant{
		{Name: "etag", New: func() celeris.HandlerFunc { return etag.New() }},
	}
}

func TestTakenRequestIsNotFlushed(t *testing.T) {
	takentest.NotFlushed(t, "GET", takenVariants()...)
}

func TestAnsweredThenDetachedIsStillReported(t *testing.T) {
	takentest.StillReported(t, "GET", takenVariants()...)
}
