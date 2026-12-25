//go:build linux

package celeris

import (
	"sync"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// CloseMarkedForTest1855 returns a channel that is closed when c's detached
// request is marked close-when-sent, which the goroutine that waits for done
// does once done has been called and the handler has returned (celeris#1855).
// nil where the connection has no such mark (std). Call it in the handler,
// after Detach and before anything else writes.
func CloseMarkedForTest1855(c *Context) <-chan struct{} {
	set := c.stream.OnWSSetIdleDeadline
	if set == nil {
		return nil
	}
	marked := make(chan struct{})
	var once sync.Once
	c.stream.OnWSSetIdleDeadline = func(ns int64) {
		set(ns)
		if ns == stream.IdleDeadlineCloseWhenSent {
			once.Do(func() { close(marked) })
		}
	}
	return marked
}
