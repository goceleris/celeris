package sse

// HoldClientLock takes c's lock, the one every write to its stream is made
// under, and returns the function that releases it: a test stops c's writers
// with it (TestStartOnSlowSubscriberSend1595 stops a Broker's drain, so that
// the subscriber's queue fills before the stream has started).
func HoldClientLock(c *Client) (release func()) {
	c.mu.Lock()
	return c.mu.Unlock
}
