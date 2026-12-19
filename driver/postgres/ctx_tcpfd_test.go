//go:build unix

package postgres

import (
	"context"
	"testing"
	"time"
)

// The rolling read deadline needs the MSG_DONTWAIT peek of the conn, not only of the
// platform (cancel.go, pgConn.rolling): a conn whose raw socket handle could not be
// read (tcpFd == 0) has no peek and takes the mode without the rolling deadline,
// whatever rollingReadDeadline says. These tests force the platform's variable to
// true and the conn's tcpFd to 0. The file is built on unix only: Windows has no handle,
// so there is nothing to compare there (a skip would be a CI failure, not coverage).

// zeroTCPFd makes the conn p holds (it dials one, then keeps it: the pool has a
// single slot) one whose handle could not be read, or leaves it as dialed.
func zeroTCPFd(t *testing.T, p *Pool, zero bool) {
	t.Helper()
	ctx := context.Background()
	c, err := p.acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !zero && c.tcpFd == 0 {
		p.release(c)
		t.Fatal("a conn dialed on unix has no raw socket handle (tcpFd 0): the peek is missing")
	}
	if zero {
		c.tcpFd = 0
	}
	if got := c.rolling(); got == zero {
		t.Fatalf("rolling() = %v with rollingReadDeadline true and tcpFd %d", got, c.tcpFd)
	}
	p.release(c)
}

// With rollingReadDeadline true, a conn with tcpFd 0 takes the path without the
// rolling deadline: its statements arm the watch at once and set no read deadline,
// and a conn with its handle rolls (it sets the rolling deadline, and arms nothing
// for a quick statement).
//
// The bound is tcpFdBound (withBound), not the default 2 ms: what is asserted is
// that a conn that rolls arms nothing for a statement answered inside the bound,
// not how fast a loaded machine answers. With 2 ms, a runner that did not run the
// client for 1 to 2 ms between the write and the reply (the Coverage job of
// 8c58a060: -race, atomic coverage, 4 CPUs) made a quick statement a waiting one.
// A reply held past tcpFdBound is still seen armed.
func TestRollingReadDeadlineNeedsTheConnsTCPFdNoRolling(t *testing.T) {
	const tcpFdBound = time.Second
	for _, zero := range []bool{true, false} {
		name := "tcpFd>0"
		if zero {
			name = "tcpFd==0"
		}
		t.Run(name, func(t *testing.T) {
			withBound(t, tcpFdBound)
			f := startMarkerPG(t)
			p := openMarkerPool(t, f)
			if _, err := marker(context.Background(), p, "warm"); err != nil {
				t.Fatal(err)
			}
			zeroTCPFd(t, p, zero)
			armed := countArmed(t)
			l := logReadDeadlinesAsIs(t)
			cctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			const n = 20
			for range n {
				if _, err := marker(cctx, p, "q"); err != nil {
					t.Fatal(err)
				}
			}
			if zero {
				if got := armed.Load(); got != n {
					t.Fatalf("the watch was armed %d times for %d statements, want once each", got, n)
				}
				if got := l.all(); len(got) != 0 {
					t.Fatalf("socket deadlines set = %v, want none (no rolling deadline for a conn without a tcpFd)", got)
				}
				return
			}
			if got := armed.Load(); got != 0 {
				t.Fatalf("the watch was armed %d times for quick statements on a conn that rolls, want none", got)
			}
			if got := l.all(); len(got) == 0 {
				t.Fatal("no rolling deadline was set on a conn that rolls")
			}
		})
	}
}

// The COPY reader of a conn with tcpFd 0 sets no deadline either, with the variable
// true: its 50 ms loop is the conn's rolling mode, and this one does not roll.
func TestCopyDirectReaderNeedsTheConnsTCPFdNoRolling(t *testing.T) {
	const wait = 260 * time.Millisecond
	for _, zero := range []bool{true, false} {
		name := "tcpFd>0"
		if zero {
			name = "tcpFd==0"
		}
		t.Run(name, func(t *testing.T) {
			withRolling(t, true)
			p := openDirectPoolCapped(t, slowCopyServer(t, wait, false))
			zeroTCPFd(t, p, zero)
			got := deadlineLog(t)
			if err := copyWithin(context.Background(), t, p, "to", 5*time.Second); err != nil {
				t.Fatalf("COPY to: %v", err)
			}
			n := len(got())
			if zero && n != 0 {
				t.Fatalf("the reader of a conn without a tcpFd set %d read deadlines, want none", n)
			}
			if !zero && n < 3 {
				t.Fatalf("the reader of a conn with a tcpFd set %d read deadlines, want its 50 ms loop (at least 3)", n)
			}
		})
	}
}
