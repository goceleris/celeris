package async

import (
	"context"
	"errors"
	"testing"
)

// TestErrPoolClosedMatchesARegisteredAlias: a driver's sentinel registered
// with AliasClosedError matches ErrPoolClosed with errors.Is, also wrapped;
// an unregistered error does not; ErrPoolClosed still matches itself and
// keeps its message; and a closed pool's Acquire returns it.
func TestErrPoolClosedMatchesARegisteredAlias(t *testing.T) {
	driverClosed := errors.New("driver: pool is closed")
	other := errors.New("driver: something else")
	saved := closedAliases
	t.Cleanup(func() { closedAliases = saved })
	AliasClosedError(driverClosed)

	if !errors.Is(ErrPoolClosed, ErrPoolClosed) {
		t.Fatal("ErrPoolClosed does not match itself")
	}
	if got := ErrPoolClosed.Error(); got != "celeris/async: pool is closed" {
		t.Fatalf("message %q changed", got)
	}
	if !errors.Is(ErrPoolClosed, driverClosed) {
		t.Fatal("ErrPoolClosed does not match the registered driver sentinel")
	}
	if !errors.Is(errors.Join(errors.New("ctx"), ErrPoolClosed), driverClosed) {
		t.Fatal("a wrapped ErrPoolClosed does not match the registered driver sentinel")
	}
	if errors.Is(ErrPoolClosed, other) {
		t.Fatal("ErrPoolClosed matches an unregistered error")
	}
	p := NewPool[*fakeConn](PoolConfig{NumWorkers: 1, MaxOpen: 1}, func(context.Context, int) (*fakeConn, error) { return newFake(0), nil })
	_ = p.Close()
	if _, err := p.Acquire(context.Background(), 0); !errors.Is(err, driverClosed) {
		t.Fatalf("a closed pool's Acquire returned %v, want an error matching the driver sentinel", err)
	}
}
