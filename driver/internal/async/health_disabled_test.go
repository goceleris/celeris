package async

import (
	"context"
	"testing"
	"time"
)

// TestPoolNoHealthLoopForNonPositiveInterval pins that a zero or negative
// HealthCheck interval starts no background sweep, and that a positive one does.
// The postgres driver maps its own zero to a 30 s default and passes a negative
// value through, so a negative WithHealthCheck disables the sweep.
func TestPoolNoHealthLoopForNonPositiveInterval(t *testing.T) {
	dial := func(ctx context.Context, w int) (*fakeConn, error) { return newFake(w), nil }
	for _, c := range []struct {
		hc   time.Duration
		loop bool
	}{{0, false}, {-1, false}, {-time.Second, false}, {time.Hour, true}} {
		p := NewPool(PoolConfig{NumWorkers: 1, MaxOpen: 1, HealthCheck: c.hc}, dial)
		if got := p.hcStop != nil; got != c.loop {
			t.Errorf("HealthCheck %v: health loop started = %v, want %v", c.hc, got, c.loop)
		}
		_ = p.Close()
	}
}
