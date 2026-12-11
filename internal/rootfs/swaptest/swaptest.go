// Package swaptest replaces a directory with a symlink and back while a test
// sends requests (celeris#888). Only tests import it.
package swaptest

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Start exchanges the two names, a and b, atomically and without end, until the
// returned stop is called; stop leaves them where they began and returns the
// number of exchanges made. Between two exchanges it waits a few microseconds,
// a different time each round, so that an exchange lands at every point of a
// request. The test is skipped, and says why, where two names cannot be
// exchanged atomically.
func Start(tb testing.TB, a, b string) (stop func() int64) {
	tb.Helper()
	for range 2 {
		if err := Exchange(a, b); err != nil {
			tb.Skipf("cannot exchange two names atomically here: %v", err)
		}
	}
	var (
		done  atomic.Bool
		count atomic.Int64
		wg    sync.WaitGroup
		once  sync.Once
	)
	wg.Go(func() {
		for i := 0; !done.Load(); i++ {
			if err := Exchange(a, b); err != nil {
				tb.Errorf("exchange: %v", err)
				return
			}
			count.Add(1)
			// A busy wait: a sleep this short lasts far longer than asked.
			for t := time.Now(); time.Since(t) < time.Duration(i%37)*time.Microsecond; {
				runtime.Gosched()
			}
		}
	})
	finish := func() int64 {
		once.Do(func() {
			done.Store(true)
			wg.Wait()
			if count.Load()%2 != 0 {
				if err := Exchange(a, b); err != nil {
					tb.Errorf("exchange back: %v", err)
				}
			}
		})
		return count.Load()
	}
	tb.Cleanup(func() { finish() })
	return finish
}
