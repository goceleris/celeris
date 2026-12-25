package cache_test

import (
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/takentest"
	"github.com/goceleris/celeris/middleware/cache"
)

func takenVariants() []takentest.Variant {
	return []takentest.Variant{
		{Name: "cache", New: func() celeris.HandlerFunc { return cache.New() }},
	}
}

func TestTakenRequestIsNotFlushed(t *testing.T) {
	takentest.NotFlushed(t, "GET", takenVariants()...)
}

func TestAnsweredThenDetachedIsStillReported(t *testing.T) {
	takentest.StillReported(t, "GET", takenVariants()...)
}
