package sse

// HoldWrites blocks every write of c, and with it the drain of its queue, which
// parks on it holding the event it took off the queue, until the returned
// function is called. For the tests of package sse_test that need an event to
// wait in the queue while something else happens (celeris#732).
func HoldWrites(c *Client) (release func()) {
	c.mu.Lock()
	return c.mu.Unlock
}
