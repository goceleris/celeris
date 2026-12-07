package postgres

import (
	"errors"
	"testing"

	"github.com/goceleris/celeris/driver/internal/async"
)

// TestInnerPoolClosedErrorIsErrPoolClosed: the inner pool's closed error, which
// a call can get if it passed the Pool's own closed check just before Close set
// the flag, matches ErrPoolClosed with errors.Is.
func TestInnerPoolClosedErrorIsErrPoolClosed(t *testing.T) {
	if !errors.Is(async.ErrPoolClosed, ErrPoolClosed) {
		t.Fatal("errors.Is(async.ErrPoolClosed, postgres.ErrPoolClosed) is false")
	}
}
