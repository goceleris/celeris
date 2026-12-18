package sse

import (
	"context"
	"runtime"
	"testing"
)

// TestStartHoldMemoryBound1595: what a Client holds before its stream has
// started is bounded by what it really costs, not by the bytes it will send
// (celeris#1595). A Client is filled with small writes of each kind to three
// quarters of a lowered limit, and the heap it then holds (after a GC) is at
// most holdFactor times what the hold counts, which is at most the limit. Before
// the hold kept its bytes in one buffer, an empty comment held 22 times its
// count, a small prepared event 10 times and a small blocking Send 12 times.
func TestStartHoldMemoryBound1595(t *testing.T) {
	const limit = 2 << 20
	// holdFactor is the stated bound: the hold's buffers grow by doubling, so
	// the memory is at most about twice the count; the rest is the allocator's
	// rounding.
	const holdFactor = 2.5
	SetHoldLimit(t, limit)
	pe := NewPreparedEvent(Event{Data: "x"})
	for _, tc := range []struct {
		name  string
		write func(c *Client) error
	}{
		{"SendComment-empty", func(c *Client) error { return c.SendComment("") }},
		{"WritePreparedEvent-small", func(c *Client) error { return c.WritePreparedEvent(pe) }},
		{"Send-blocking-small", func(c *Client) error { return c.Send(Event{Data: "x"}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// The heap is the whole process's: a goroutine another test left
			// behind can allocate during a reading. So the measurement is made
			// three times, each on a fresh Client after a collection, and the
			// smallest factor is judged: a flake needs three noisy readings.
			best := -1.0
			var bestWrites, bestCounted int
			var bestGrown int64
			for attempt := 0; attempt < 3; attempt++ {
				c := acquireClient(ctx, nil, cancel, "")
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				writes, counted := 0, 0
				for counted < limit*3/4 {
					if err := tc.write(c); err != nil {
						t.Fatalf("write %d before the limit: %v", writes+1, err)
					}
					writes++
					_, counted = HeldWrites(c)
				}
				runtime.GC()
				runtime.ReadMemStats(&after)
				grown := int64(after.HeapAlloc) - int64(before.HeapAlloc)
				factor := float64(grown) / float64(counted)
				runtime.KeepAlive(c)
				if best < 0 || factor < best {
					best, bestWrites, bestCounted, bestGrown = factor, writes, counted, grown
				}
			}
			t.Logf("%s: %d writes, %d bytes counted, heap %d (%.2fx, the smallest of three)", tc.name, bestWrites, bestCounted, bestGrown, best)
			if best > holdFactor {
				t.Errorf("%s: the hold takes %.1fx the %d bytes it counts (heap %d), want at most %.1fx", tc.name, best, bestCounted, bestGrown, holdFactor)
			}
		})
	}
}
