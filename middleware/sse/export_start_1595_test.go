package sse

import "testing"

// HoldClientLock takes c's lock, the one every write to its stream is made
// under, and returns the function that releases it: a test stops c's writers
// with it (TestStartOnSlowSubscriberSend1595 stops a Broker's drain, so that
// the subscriber's queue fills before the stream has started).
func HoldClientLock(c *Client) (release func()) {
	c.mu.Lock()
	return c.mu.Unlock
}

// HeldWrites reports how many direct writes c holds for its start, and their
// bytes: zero once the stream has started.
func HeldWrites(c *Client) (n, bytes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pre == nil {
		return 0, 0
	}
	return len(c.pre.held), c.pre.bytes
}

// SetHoldLimit sets, for the rest of t, how much a Client holds before its
// stream has started for the writes that have no bound of their own (64 MiB
// otherwise), so that a test reaches it without holding 64 MiB. The tests that
// call it do not run in parallel.
func SetHoldLimit(t *testing.T, n int) {
	t.Helper()
	old := holdLimit.Load()
	holdLimit.Store(int64(n))
	t.Cleanup(func() { holdLimit.Store(old) })
}
