package postgres

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
)

// The COPY reader of a direct conn (startDirectReader) re-armed a 50 ms read
// deadline in a loop. Where the Go net poller can miss a reset after a read timed
// out on a deadline (Windows, #1673) that loop could time out for ever, and a COPY
// under a context that never ends then waited for ever. With rollingReadDeadline
// false the reader sets no deadline: it blocks in a plain read. These tests run in
// both modes on every platform.

// copyResetServer answers a COPY with the first half of its CopyOutResponse (TO
// STDOUT) or CopyInResponse (FROM STDIN), after a delay that sweeps 1.0 to 2.4 ms
// across the conns it accepts, then resets the connection (SetLinger(0), Close).
func copyResetServer(t *testing.T) string {
	t.Helper()
	var mu sync.Mutex
	conns := 0
	return startFakePG(t, func(c net.Conn) {
		mu.Lock()
		n := conns
		conns++
		mu.Unlock()
		delay := time.Duration(1000+(n*7)%1400) * time.Microsecond
		fakePGTrustStartupB(t, c, 1, 2, func(c net.Conn) {
			for {
				typ, body, err := readMsg(c)
				if err != nil || typ == protocol.MsgTerminate {
					return
				}
				if typ != protocol.MsgQuery {
					continue
				}
				var resp []byte
				if strings.Contains(string(body), "TO STDOUT") {
					resp = pgMsg(protocol.BackendCopyOutResponse, []byte{0, 0, 1, 0, 0})
				} else {
					resp = pgMsg(protocol.BackendCopyInResponse, []byte{0, 0, 1, 0, 0})
				}
				time.Sleep(delay)
				_, _ = c.Write(resp[:len(resp)/2])
				if tc, ok := c.(*net.TCPConn); ok {
					_ = tc.SetLinger(0)
				}
				_ = c.Close()
				return
			}
		})
	})
}

// copyCall runs one COPY of the direction dir ("to" or "from") on p.
func copyCall(ctx context.Context, p *Pool, dir string) error {
	if dir == "to" {
		return p.CopyTo(ctx, "COPY (SELECT g FROM t) TO STDOUT", func([]byte) error { return nil })
	}
	_, err := p.CopyFrom(ctx, "t", []string{"g"}, CopyFromSlice([][]any{{int64(1)}}))
	return err
}

// copyWithin runs copyCall and fails the test, with every stack, if it does not
// return within d.
func copyWithin(ctx context.Context, t *testing.T, p *Pool, dir string, d time.Duration) error {
	t.Helper()
	errc := make(chan error, 1)
	go func() { errc <- copyCall(ctx, p, dir) }()
	select {
	case err := <-errc:
		return err
	case <-time.After(d):
		t.Fatalf("COPY %s did not return within %v\n%s", dir, d, allStacks())
		return nil
	}
}

// openDirectPoolCapped is openDirectPool whose cleanup does not wait for ever for a
// conn that a call that never returned holds.
func openDirectPoolCapped(t *testing.T, addr string) *Pool {
	t.Helper()
	host, port, _ := net.SplitHostPort(addr)
	p, err := Open("postgres://u@"+host+":"+port+"/d?sslmode=disable", WithMaxOpen(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		done := make(chan struct{})
		go func() { _ = p.Close(); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
	return p
}

// A COPY whose first reply is cut off and followed by a reset ends with a
// connection-loss error, within a bound, under a context that never ends and under
// one with a deadline, in both modes of the reader.
func TestCopyDirectReaderGetsTheResetNoRollingAndRolling(t *testing.T) {
	for _, rolling := range []bool{false, true} {
		t.Run(fmt.Sprintf("rolling=%v", rolling), func(t *testing.T) {
			withRolling(t, rolling)
			addr := copyResetServer(t)
			p := openDirectPoolCapped(t, addr)
			never, cancel := context.WithCancel(context.Background())
			defer cancel()
			timed, cancelT := context.WithTimeout(context.Background(), time.Hour)
			defer cancelT()
			for _, tc := range []struct {
				name string
				ctx  context.Context
			}{
				{"never ending", never},
				{"TODO", context.TODO()},
				{"deadline", timed},
			} {
				for _, dir := range []string{"to", "from"} {
					for i := range 40 {
						err := copyWithin(tc.ctx, t, p, dir, 3*time.Second)
						if err == nil || !errors.Is(err, ErrClosed) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
							t.Fatalf("%s COPY %s, iteration %d: got %v, want a connection-loss error (ErrClosed)", tc.name, dir, i, err)
						}
					}
				}
			}
		})
	}
}

// slowCopyServer answers a COPY after a pause of d: COPY TO sends its
// CopyOutResponse, waits d, then one row and the end; COPY FROM sends its
// CopyInResponse, reads the data up to CopyDone, waits d, then completes. A COPY
// FROM under a context that ends is answered with nothing when silentFrom is set.
func slowCopyServer(t *testing.T, d time.Duration, silentFrom bool) string {
	t.Helper()
	return startFakePG(t, func(c net.Conn) {
		fakePGTrustStartupB(t, c, 1, 2, func(c net.Conn) {
			for {
				typ, body, err := readMsg(c)
				if err != nil || typ == protocol.MsgTerminate {
					return
				}
				if typ != protocol.MsgQuery {
					continue
				}
				var out []byte
				add := func(mt byte, p []byte) { out = append(out, pgMsg(mt, p)...) }
				if strings.Contains(string(body), "TO STDOUT") {
					_, _ = c.Write(pgMsg(protocol.BackendCopyOutResponse, []byte{0, 0, 1, 0, 0}))
					time.Sleep(d)
					add(protocol.BackendCopyData, []byte("1\n"))
					add(protocol.BackendCopyDone, nil)
				} else {
					if silentFrom {
						continue
					}
					_, _ = c.Write(pgMsg(protocol.BackendCopyInResponse, []byte{0, 0, 1, 0, 0}))
					for {
						mt, _, err := readMsg(c)
						if err != nil {
							return
						}
						if mt == 'c' || mt == 'f' {
							break
						}
					}
					time.Sleep(d)
				}
				add(protocol.BackendCommandComplete, append([]byte("COPY 1"), 0))
				add(protocol.BackendReadyForQuery, []byte{'I'})
				_, _ = c.Write(out)
			}
		})
	})
}

// deadlineLog records the read deadlines the COPY reader puts on the socket (they
// go through setCtxReadDeadline, which testHookReadDeadline sees).
func deadlineLog(t *testing.T) func() []time.Time {
	t.Helper()
	var mu sync.Mutex
	var got []time.Time
	h := func(d time.Time) {
		mu.Lock()
		got = append(got, d)
		mu.Unlock()
	}
	testHookReadDeadline.Store(&h)
	t.Cleanup(func() { testHookReadDeadline.Store(nil) })
	return func() []time.Time {
		mu.Lock()
		defer mu.Unlock()
		return append([]time.Time(nil), got...)
	}
}

// With no rolling deadline the COPY reader sets no read deadline while it waits
// (a COPY that waits 260 ms would otherwise re-arm one about five times); with it,
// the reader re-arms its 50 ms deadline as it always did. The COPY itself completes
// in both modes, under a context that never ends and under one with a deadline.
func TestCopyDirectReaderSetsNoDeadlineWhileItWaitsNoRolling(t *testing.T) {
	const wait = 260 * time.Millisecond
	for _, rolling := range []bool{false, true} {
		for _, dir := range []string{"to", "from"} {
			for _, kind := range []string{"never ending", "deadline"} {
				t.Run(fmt.Sprintf("rolling=%v/%s/%s", rolling, dir, kind), func(t *testing.T) {
					withRolling(t, rolling)
					p := openDirectPoolCapped(t, slowCopyServer(t, wait, false))
					ctx := context.Background()
					if kind == "deadline" {
						var cancel context.CancelFunc
						ctx, cancel = context.WithTimeout(ctx, time.Hour)
						defer cancel()
					}
					got := deadlineLog(t)
					if err := copyWithin(ctx, t, p, dir, 5*time.Second); err != nil {
						t.Fatalf("COPY %s: %v", dir, err)
					}
					n := len(got())
					if !rolling && n != 0 {
						t.Fatalf("the reader set %d read deadlines, want none without the rolling deadline", n)
					}
					if rolling && n < 3 {
						t.Fatalf("the reader set %d read deadlines in %v, want its 50 ms loop (at least 3)", n, wait)
					}
				})
			}
		}
	}
}

// A context that ends while a COPY FROM waits for its CopyInResponse ends the call
// with the context's error at once, with no help of the reader's deadline, which does
// not exist in the mode without the rolling deadline.
func TestCopyDirectContextEndsNoRolling(t *testing.T) {
	for _, rolling := range []bool{false, true} {
		for _, kind := range []string{"deadline", "cancel"} {
			t.Run(fmt.Sprintf("rolling=%v/%s", rolling, kind), func(t *testing.T) {
				withRolling(t, rolling)
				p := openDirectPoolCapped(t, slowCopyServer(t, 0, true))
				ctx, cancel := ctxEnds(kind, 150*time.Millisecond)
				defer cancel()
				got := deadlineLog(t)
				start := time.Now()
				err := copyWithin(ctx, t, p, "from", 3*time.Second)
				want := context.DeadlineExceeded
				if kind == "cancel" {
					want = context.Canceled
				}
				if !errors.Is(err, want) {
					t.Fatalf("got %v, want %v", err, want)
				}
				if d := time.Since(start); d > time.Second {
					t.Fatalf("the call returned %v after it began, the context ended after 150ms", d)
				}
				if n := len(got()); !rolling && n != 0 {
					t.Fatalf("the reader set %d read deadlines, want none", n)
				}
			})
		}
	}
}
