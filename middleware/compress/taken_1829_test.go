package compress_test

import (
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/takentest"
	"github.com/goceleris/celeris/middleware/compress"
)

func takenVariants() []takentest.Variant {
	return []takentest.Variant{
		{Name: "compress", New: func() celeris.HandlerFunc { return compress.New() }},
	}
}

func TestTakenRequestIsNotFlushed(t *testing.T) {
	takentest.NotFlushed(t, "GET", takenVariants()...)
}

func TestAnsweredThenDetachedIsStillReported(t *testing.T) {
	takentest.StillReported(t, "GET", takenVariants()...)
}
