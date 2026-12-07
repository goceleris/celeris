package postgres

import (
	"context"
	"errors"
	"testing"
)

// TestAcquireOnAClosedInnerPoolReturnsErrPoolClosed drives, deterministically,
// the window where a call passed the Pool's own closed check just before Close
// set the flag: the Pool's flag is still false while the inner pool is already
// closed, so acquire gets the inner pool's closed error from its Acquire. The
// caller must be able to match ErrPoolClosed (innerAcquireErr).
func TestAcquireOnAClosedInnerPoolReturnsErrPoolClosed(t *testing.T) {
	p, err := Open("postgres://u:p@127.0.0.1:1/db?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	_ = p.inner.Close() // Close's own first step, before p.closed is read again
	_, err = p.acquire(context.Background())
	if err == nil {
		t.Fatal("acquire on a closed inner pool returned no error")
	}
	if !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("acquire on a closed inner pool returned %v, which does not match ErrPoolClosed", err)
	}
}
