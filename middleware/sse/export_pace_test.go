package sse

import "testing"

// ClientUnsent is what the client's StreamWriter reports as unsent: the
// engine's backlog for the connection. It is the test-only door of the tests
// in package sse_test to the figure the pacing is measured against.
func ClientUnsent(c *Client) int { return c.sw.Unsent() }

// PaceHigh is the mark above which a paced write waits, for the bound a test
// checks Unsent against.
func PaceHigh() int { return int(paceHigh.Load()) }

// SetPace sets the pacing marks for the rest of t: a short stream then
// exercises the wait without sending tens of MiB. The tests that call it do not
// run in parallel.
func SetPace(t *testing.T, high, low int) {
	t.Helper()
	h, l := paceHigh.Load(), paceLow.Load()
	paceHigh.Store(int64(high))
	paceLow.Store(int64(low))
	t.Cleanup(func() { paceHigh.Store(h); paceLow.Store(l) })
}
