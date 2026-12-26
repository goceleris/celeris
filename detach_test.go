package celeris

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/mono"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/observe"
)

// ---- from close_at_done_1770_test.go ----

// celeris#1770: done called, with the handler returned, while a Close is
// running, and the Close then fails.
// done finds the writer claimed by the Close and leaves it; the Close, giving
// the claim up, must not leave the writer open: from done on every Write, Flush
// and WriteHeader answers ErrStreamEnded and reaches no engine. (Where done
// ends the response: the native HTTP/1 writer, a stream.DoneCompleter.)

type doneDuringClose1770 struct {
	closer1766
	during func()
}

func (d *doneDuringClose1770) Close(s *stream.Stream) error {
	if during := d.during; during != nil {
		d.during = nil
		during()
	}
	return d.closer1766.Close(s)
}

func (d *doneDuringClose1770) CompleteDetached(*stream.Stream, bool) bool { return true }

var _ stream.DoneCompleter = (*doneDuringClose1770)(nil)

func TestFailedCloseDoesNotReopenAfterDone1770(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	t.Cleanup(s.Release)
	rec := &doneDuringClose1770{}
	s.ResponseWriter = rec
	c := acquireContext(s)
	done := c.Detach()
	sw := c.StreamWriter()
	if _, err := sw.Write([]byte("first")); err != nil {
		t.Fatal(err)
	}
	boom := errors.New("the close failed")
	rec.during, rec.closeErr = func() { c.handlerReturned(); done() }, boom
	if err := sw.Close(); !errors.Is(err, boom) {
		t.Fatalf("Close = %v, want the engine's error", err)
	}
	sent := slices.Clone(rec.streamed)
	if n, err := sw.Write([]byte("late")); n != 0 || !errors.Is(err, ErrStreamEnded) {
		t.Errorf("Write after done = (%d, %v), want (0, ErrStreamEnded)", n, err)
	}
	if err := sw.Flush(); !errors.Is(err, ErrStreamEnded) {
		t.Errorf("Flush after done = %v, want ErrStreamEnded", err)
	}
	if err := sw.WriteHeader(200, nil); !errors.Is(err, ErrStreamEnded) {
		t.Errorf("WriteHeader after done = %v, want ErrStreamEnded", err)
	}
	if !slices.Equal(rec.streamed, sent) {
		t.Errorf("the engine saw %v after done, want %v", rec.streamed, sent)
	}
}

// ---- from detach_close_1768_test.go ----

// celeris#1768, engine-free (conn.ProcessH1, the native HTTP/1 adapter): what a
// finished detached request leaves for the engine, and what it puts on the wire.
// The mark is the idle deadline: math.MinInt64 to close once what is queued has
// been sent (a cut response too), 0 for a connection left alone.
func TestDetachedRequestMarksItsClose1768(t *testing.T) {
	const closeWhenSent, alone = math.MinInt64, int64(0)
	cases := []struct {
		name string
		take bool
		h    func(c *Context, sw *StreamWriter)
		want int64
		// head is what the response ends with, or all of it when exact.
		closeHeads int
	}{
		{"nothing", false, func(*Context, *StreamWriter) {}, closeWhenSent, 1},
		{"stream", true, func(_ *Context, sw *StreamWriter) { _, _ = sw.Write([]byte("x")) }, closeWhenSent, 1},
		{"interim-then-head", true, func(_ *Context, sw *StreamWriter) {
			_ = sw.WriteHeader(103, [][2]string{{"link", "</a.css>"}})
			_ = sw.WriteHeader(200, nil)
		}, closeWhenSent, 1},
		{"cut", true, func(_ *Context, sw *StreamWriter) {
			_ = sw.WriteHeader(200, [][2]string{{"content-length", "10"}})
			_, _ = sw.Write([]byte("hello"))
		}, closeWhenSent, 1},
		// The close after done replaces a deadline the request set, the expired
		// one too (its grace is 1 s; the close after done is not).
		{"expired-by-the-caller", true, func(c *Context, sw *StreamWriter) {
			_, _ = sw.Write([]byte("x"))
			c.SetWSIdleDeadline(1)
		}, closeWhenSent, 1},
		// A whole response whose head is written once Shutdown has begun (the
		// engine's flag, set below before the goroutine writes). It is here,
		// not against a listening server: a Shutdown with nothing else in
		// flight closes a detached connection before its goroutine writes.
		{"head-after-shutdown-began", true, func(_ *Context, sw *StreamWriter) {
			_ = sw.WriteHeader(200, nil)
			_, _ = sw.Write([]byte("x"))
			_ = sw.Close()
		}, closeWhenSent, 1},
		{"upgraded", false, func(*Context, *StreamWriter) {}, alone, 0},
		{"raw", false, func(c *Context, _ *StreamWriter) { c.WSRawWriteFn()([]byte("RAW")) }, alone, 0},
		{"raw-then-writer", true, func(c *Context, sw *StreamWriter) {
			c.WSRawWriteFn()([]byte("RAW"))
			_, _ = sw.Write([]byte("x"))
		}, alone, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			var out []byte
			write := func(b []byte) { mu.Lock(); defer mu.Unlock(); out = append(out, b...) }
			read := func() string { mu.Lock(); defer mu.Unlock(); return string(out) }
			state := conn.NewH1State()
			state.RawWriteFn = write
			shutdown := new(atomic.Bool)
			state.Shutdown = shutdown
			state.OnDetach = func() {
				state.UpdateWriteFn(write)
				state.Detached.Store(true)
			}
			returned := make(chan struct{})
			srv := New(Config{})
			srv.GET("/d", func(c *Context) error {
				if tc.name == "upgraded" && !c.UpgradeWebSocket(func([]byte) {}) {
					t.Error("no upgrade")
				}
				done := c.Detach()
				// The handler takes the StreamWriter, as sse.New does: a take on
				// the goroutine stores c.written while Next may still read it.
				var sw *StreamWriter
				if tc.take {
					sw = c.StreamWriter()
				}
				go func() {
					defer close(returned)
					defer done()
					if tc.name == "head-after-shutdown-began" {
						shutdown.Store(true)
					}
					tc.h(c, sw)
				}()
				return nil
			})
			_ = conn.ProcessH1(context.Background(), []byte("GET /d HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, write)
			<-returned
			for deadline := time.Now().Add(2 * time.Second); tc.want != alone && state.IdleDeadlineNs.Load() != tc.want && time.Now().Before(deadline); {
				time.Sleep(time.Millisecond)
			}
			time.Sleep(50 * time.Millisecond)
			if got := state.IdleDeadlineNs.Load(); got != tc.want {
				t.Errorf("idle deadline %d, want %d; wire %q", got, tc.want, read())
			}
			got := read()
			if n := strings.Count(got, "connection: close\r\n"); n != tc.closeHeads {
				t.Errorf("%d heads say connection: close, want %d: %q", n, tc.closeHeads, got)
			}
			if head, _, ok := strings.Cut(got, "\r\n\r\n"); ok && strings.HasPrefix(got, "HTTP/1.1 1") &&
				strings.Contains(head, "connection: close") {
				t.Errorf("an interim head says close: %q", got)
			}
			if tc.want == alone && strings.Contains(got, "HTTP/") {
				t.Errorf("an HTTP head on a connection of the request's own: %q", got)
			}

			// What the peer sends next: once the close is marked it is dropped,
			// and before that the connection is closed on it, as before.
			err := conn.ProcessH1(context.Background(), []byte("GET /d HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, write)
			switch {
			case tc.name == "upgraded": // delivered to the callback
				if err != nil {
					t.Errorf("bytes for an upgraded connection: %v", err)
				}
			case tc.want == closeWhenSent:
				if err != nil || read() != got {
					t.Errorf("bytes behind a finished request: %v, wire grew to %q", err, read())
				}
			default:
				if err == nil {
					t.Error("bytes on a detached connection that is not closing were accepted")
				}
			}
		})
	}
}

// ---- from detach_elapsed_889_test.go ----

// TestDetachSnapshotElapsedFromStartTimeNs889 pins the elapsed time the done
// func of Context.Detach records for the metrics collector. The native engines
// set Stream.StartTimeNs and HandleStream then leaves Context.startTime the
// zero Time (it is materialized lazily by StartTime), so an elapsed computed
// with time.Since(c.startTime) was the maximum Duration, about 292 years.
func TestDetachSnapshotElapsedFromStartTimeNs889(t *testing.T) {
	srv := New(Config{})
	got := make(chan time.Duration, 1)
	srv.GET("/d", func(c *Context) error {
		// OnRelease runs in the release goroutine, after done() closed the
		// channel and before the fields are cleared, so the snapshot is read
		// in the order the metrics goroutine reads it.
		c.OnRelease(func() {
			if snap := c.detachSnap; snap != nil {
				got <- snap.elapsed
			} else {
				got <- -1
			}
		})
		done := c.Detach()
		go func() {
			time.Sleep(20 * time.Millisecond)
			done()
		}()
		return nil
	})
	adapter := &routerAdapter{server: srv}

	s, _ := newTestStream("GET", "/d")
	defer s.Release()
	s.StartTimeNs = mono.Now()
	if err := adapter.HandleStream(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	select {
	case el := <-got:
		if el < 20*time.Millisecond || el > time.Minute {
			t.Errorf("recorded elapsed = %v, want between 20ms (the handler's sleep) and 1m", el)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the Context was not released")
	}
}

// ---- from detach_failure_native_1787_test.go ----

// A detached request whose handler returned an error or panicked, and which has
// sent no final response when done was called and the handler returned, is
// answered with the default error answer: engine-free (conn.ProcessH1, the
// native HTTP/1 adapter of epoll, io_uring and Adaptive), so that the native
// path is tested on every platform. internal/cutanswer1787test has the engines.

// rig1787 serves one request on the native adapter with Detach's hooks
// installed, waits until the request is recorded, and returns what was written
// and the collector's 5xx count.
func rig1787(t *testing.T, onError func(*Context, error), method string, h HandlerFunc) (string, uint64) {
	t.Helper()
	srv := New(Config{Logger: slog.New(slog.DiscardHandler)})
	if onError != nil {
		srv.OnError(onError)
	}
	srv.Any("/d", h)
	var mu sync.Mutex
	var out []byte
	write := func(b []byte) { mu.Lock(); defer mu.Unlock(); out = append(out, b...) }
	state := conn.NewH1State()
	state.OnDetach = func() {
		state.UpdateWriteFn(write)
		state.RawWriteFn = write
		state.Detached.Store(true)
	}
	_ = conn.ProcessH1(context.Background(), []byte(method+" /d HTTP/1.1\r\nHost: x\r\n\r\n"), state,
		&routerAdapter{server: srv, errorHandler: srv.errorHandler}, write)
	snap := waitRecorded1774(t, srv, 1)
	mu.Lock()
	defer mu.Unlock()
	return string(out), snap.ErrorsTotal
}

// detached1787 sets a header, detaches, ends in the given shape and fails.
func detached1787(shape string, fail func() error) HandlerFunc {
	return func(c *Context) error {
		c.SetHeader("x-set", "v")
		done := c.Detach()
		c.SetHeader("x-after", "v2")
		if strings.HasPrefix(shape, "writer-") {
			_ = c.StreamWriter()
		}
		switch strings.TrimPrefix(shape, "writer-") {
		case "deferred":
			defer done()
		case "later":
			go func() {
				time.Sleep(20 * time.Millisecond)
				done()
			}()
		default:
			done()
		}
		return fail()
	}
}

func TestDetachedFailureNativeH1Answered1787(t *testing.T) {
	kinds := []struct {
		name, status, body string
		errors5xx          uint64
		recovering         bool
		fail               func() error
	}{
		{name: "error", status: "500", body: "Internal Server Error", errors5xx: 1, fail: func() error { return errors.New("boom") }},
		{name: "http503", status: "503", body: "down", errors5xx: 1, fail: func() error { return NewHTTPError(503, "down") }},
		{name: "http404", status: "404", body: "gone", fail: func() error { return NewHTTPError(404, "gone") }},
		{name: "panic", status: "500", body: "Internal Server Error", errors5xx: 1, fail: func() error { panic("kaboom") }},
		// As middleware/recovery, which this package cannot import: its
		// answer is refused after Detach, and it returns the refusal.
		{name: "panic-recovered", status: "500", body: "Internal Server Error", errors5xx: 1, recovering: true,
			fail: func() error { panic("kaboom") }},
	}
	for _, k := range kinds {
		for _, shape := range []string{"deferred", "later", "inline", "writer-deferred", "writer-later", "writer-inline"} {
			for _, onError := range []bool{false, true} {
				for _, method := range []string{"GET", "HEAD"} {
					name := k.name + "/" + shape + "/" + method
					if onError {
						name += "/onerror"
					}
					t.Run(name, func(t *testing.T) {
						var oe func(*Context, error)
						if onError {
							oe = func(c *Context, _ error) { _ = c.String(418, "custom") }
						}
						h := detached1787(shape, k.fail)
						if k.recovering {
							inner := h
							h = func(c *Context) (err error) {
								defer func() {
									if r := recover(); r != nil {
										err = c.JSON(500, "recovered")
									}
								}()
								return inner(c)
							}
						}
						got, errs := rig1787(t, oe, method, h)
						body := k.body
						if method == "HEAD" {
							body = ""
						}
						if !strings.HasPrefix(got, "HTTP/1.1 "+k.status+" ") || !strings.HasSuffix(got, "\r\n\r\n"+body) ||
							strings.Count(got, "HTTP/1.1") != 1 {
							t.Fatalf("want a %s %q, got %q", k.status, body, got)
						}
						for _, line := range []string{"content-type: text/plain\r\n", "cache-control: no-store\r\n", "x-set: v\r\n", "connection: close\r\n"} {
							if !strings.Contains(got, line) {
								t.Errorf("missing %q: %q", line, got)
							}
						}
						if strings.Contains(got, "x-after") {
							t.Errorf("a header set after Detach went out: %q", got)
						}
						if errs != k.errors5xx {
							t.Errorf("the collector counted %d 5xx, want %d", errs, k.errors5xx)
						}
					})
				}
			}
		}
	}
}

// TestDetachedFailureNativeH1LeavesOthers1787: what is not the plain case.
func TestDetachedFailureNativeH1LeavesOthers1787(t *testing.T) {
	const raw = "HTTP/1.1 200 OK\r\ncontent-length: 3\r\n\r\nraw"
	errBoom := errors.New("boom")
	cases := []struct {
		name string
		h    HandlerFunc
		// prefix and suffix of the one response.
		prefix, suffix string
		errors5xx      uint64
	}{
		{name: "written-before-detach", h: func(c *Context) error {
			if err := c.String(201, "made"); err != nil {
				return err
			}
			defer c.Detach()()
			return errBoom
		}, prefix: "HTTP/1.1 201 ", suffix: "\r\n\r\nmade"},
		{name: "close-before-head", h: func(c *Context) error {
			defer c.Detach()()
			_ = c.StreamWriter().Close()
			return errBoom
		}, prefix: "HTTP/1.1 200 ", suffix: "\r\n\r\n"},
		{name: "interim-then-error", h: func(c *Context) error {
			defer c.Detach()()
			_ = c.StreamWriter().WriteHeader(103, nil)
			return NewHTTPError(503, "down")
		}, prefix: "HTTP/1.1 103 ", suffix: "\r\n\r\nInternal Server Error", errors5xx: 1},
		{name: "late-write", h: func(c *Context) error {
			done := c.Detach()
			sw := c.StreamWriter()
			go func() {
				defer done()
				time.Sleep(20 * time.Millisecond)
				_, _ = sw.Write([]byte("late"))
				_ = sw.Close()
			}()
			return errBoom
		}, prefix: "HTTP/1.1 200 ", suffix: "4\r\nlate\r\n0\r\n\r\n"},
		{name: "late-take", h: func(c *Context) error {
			done := c.Detach()
			go func() {
				defer done()
				_ = c.StreamWriter()
			}()
			return errBoom
		}, prefix: "HTTP/1.1 500 ", suffix: "\r\n\r\nInternal Server Error", errors5xx: 1},
		{name: "raw-write", h: func(c *Context) error {
			done := c.Detach()
			write := c.WSRawWriteFn()
			go func() {
				defer done()
				time.Sleep(20 * time.Millisecond)
				write([]byte(raw))
			}()
			return errBoom
		}, prefix: raw, suffix: raw},
		{name: "success", h: func(c *Context) error {
			defer c.Detach()()
			return nil
		}, prefix: "HTTP/1.1 200 ", suffix: "\r\n\r\n"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, errs := rig1787(t, nil, "GET", tc.h)
			wantHeads := 1
			if tc.name == "interim-then-error" {
				wantHeads = 2
			}
			if !strings.HasPrefix(got, tc.prefix) || !strings.HasSuffix(got, tc.suffix) || strings.Count(got, "HTTP/1.1") != wantHeads {
				t.Errorf("want %q ... %q, got %q", tc.prefix, tc.suffix, got)
			}
			if errs != tc.errors5xx {
				t.Errorf("the collector counted %d 5xx, want %d", errs, tc.errors5xx)
			}
		})
	}
}

// ---- from detach_ondetach_native_h1_889_test.go ----

// The native HTTP/1 engines (epoll, io_uring) keep one stream, and its
// CachedCtx, for the life of a keep-alive connection. A panic out of OnDetach
// before the engine published H1State.Detached leaves that connection open
// (sync mode, and async mode before the connection is promoted), so the
// Context the panic leaves behind is still the connection's: it must not go
// to contextPool while s.CachedCtx points at it (#889 item 33, review of
// PR #1014; the celeris#512 class).

type nativeH1Rig struct {
	adapter *routerAdapter
	state   *conn.H1State
	out     bytes.Buffer
	ctxs    chan *Context
	entry   chan bool // c.detached at the entry of /ok
}

func newNativeH1Rig(onDetach func(*conn.H1State)) *nativeH1Rig {
	r := &nativeH1Rig{ctxs: make(chan *Context, 8), entry: make(chan bool, 8)}
	srv := New(Config{})
	srv.GET("/d", func(c *Context) error {
		r.ctxs <- c
		c.Detach()
		return nil
	})
	srv.GET("/ok", func(c *Context) error {
		r.entry <- c.detached
		r.ctxs <- c
		return c.String(200, "ok")
	})
	r.adapter = &routerAdapter{server: srv}
	r.state = conn.NewH1State()
	r.state.OnDetach = func() {
		if onDetach != nil {
			onDetach(r.state)
		}
		panic("engine fault in OnDetach")
	}
	return r
}

func (r *nativeH1Rig) feed(t *testing.T, data string) {
	t.Helper()
	err := conn.ProcessH1(context.Background(), []byte(data), r.state, r.adapter,
		func(b []byte) { r.out.Write(b) })
	if err != nil {
		t.Fatalf("ProcessH1: %v", err)
	}
}

// TestDetachOnDetachPanicKeepAliveConn889: request 1 panics out of OnDetach and
// the connection stays open; request 2 arrives on the same stream.
func TestDetachOnDetachPanicKeepAliveConn889(t *testing.T) {
	r := newNativeH1Rig(nil)
	r.feed(t, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
	c1 := <-r.ctxs
	// The release goroutine of the old code runs asynchronously; give it the
	// time to Put the Context (it must not exist, or must not release).
	time.Sleep(100 * time.Millisecond)

	if !strings.Contains(r.out.String(), "HTTP/1.1 500") {
		t.Errorf("no 500 response for the request whose Detach panicked; got %q", r.out.String())
	}
	snap := r.adapter.server.Collector().Snapshot()
	if snap.RequestsTotal != 1 || snap.ErrorsTotal != 1 {
		t.Errorf("request 1 recorded as requests=%d errors=%d, want 1 and 1 (a 500)", snap.RequestsTotal, snap.ErrorsTotal)
	}
	if c1.pooled {
		t.Fatal("ALIAS: the Context is in contextPool while the open connection still caches it (s.CachedCtx)")
	}

	r.feed(t, "GET /ok HTTP/1.1\r\nHost: x\r\n\r\n")
	if stale := <-r.entry; stale {
		t.Error("request 2 ran on a Context still marked detached")
	}
	c2 := <-r.ctxs
	if c2.pooled {
		t.Error("request 2's Context is marked pooled while in use")
	}
	if !strings.Contains(r.out.String(), "HTTP/1.1 200") {
		t.Errorf("request 2 got no 200: %q", r.out.String())
	}

	// The connection closes: the Context the stream cached (request 2's, the
	// same object as request 1's) is released to the pool, and only now.
	conn.CloseH1(r.state)
	if !c1.pooled {
		t.Error("the connection closed and its cached Context was not released to the pool")
	}
	if c2 != c1 {
		t.Error("request 2 did not reuse the connection's cached Context")
	}
}

// TestDetachOnDetachPanicPipelinedRace889: both requests in one ProcessH1
// call, so request 2's acquireContext runs while a release goroutine, if the
// code starts one, resets the same Context. Meaningful under -race.
func TestDetachOnDetachPanicPipelinedRace889(t *testing.T) {
	r := newNativeH1Rig(nil)
	r.feed(t, "GET /d HTTP/1.1\r\nHost: x\r\n\r\nGET /ok HTTP/1.1\r\nHost: x\r\n\r\n")
	<-r.ctxs
	if stale := <-r.entry; stale {
		t.Error("request 2 ran on a Context still marked detached")
	}
	<-r.ctxs
	time.Sleep(100 * time.Millisecond)
	out := r.out.String()
	if !strings.Contains(out, "HTTP/1.1 500") || !strings.Contains(out, "HTTP/1.1 200") {
		t.Errorf("want a 500 then a 200, got %q", out)
	}
}

// TestDetachOnDetachPanicAfterEnginePublishedDetached889: the async-promoted
// epoll and io_uring path, where the engine's deferred hook publishes
// H1State.Detached and closes the connection before the panic reaches the
// router. The engine then skips CloseH1, so nothing else releases the
// Context, and it must still not go to the pool while the stream caches it.
func TestDetachOnDetachPanicAfterEnginePublishedDetached889(t *testing.T) {
	r := newNativeH1Rig(func(s *conn.H1State) { s.Detached.Store(true) })
	baseline := runtime.NumGoroutine()
	r.feed(t, "GET /d HTTP/1.1\r\nHost: x\r\n\r\n")
	c1 := <-r.ctxs
	time.Sleep(100 * time.Millisecond)
	if c1.pooled {
		t.Error("ALIAS: the Context is in contextPool while the stream still caches it")
	}
	if n := runtime.NumGoroutine(); n > baseline {
		t.Errorf("%d goroutines after the request, %d before: a release waiter is parked", n, baseline)
	}
}

// ---- from detach_ondetach_panic_889_test.go ----

// TestDetachOnDetachPanicReleasesTheContext889 pins that a panic out of the
// engine's OnDetach hook inside Context.Detach does not leave the Context and
// a goroutine retained for ever. Detach had set c.detached but assigned
// c.detachDone only after OnDetach, so recoverAndRelease started a goroutine
// that received from a nil channel (#889 item 33).
func TestDetachOnDetachPanicReleasesTheContext889(t *testing.T) {
	cases := []struct {
		name string
		// handlerRecovers: the handler recovers the panic itself, as
		// middleware/recovery does, so the adapter's own recover() sees nothing.
		handlerRecovers bool
	}{
		{"adapter recovers", false},
		{"handler recovers", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := New(Config{})
			released := make(chan struct{}, 1)
			srv.GET("/d", func(c *Context) error {
				c.OnRelease(func() { released <- struct{}{} })
				if tc.handlerRecovers {
					defer func() { _ = recover() }()
				}
				c.Detach()
				t.Error("Detach returned although OnDetach panicked")
				return nil
			})
			adapter := &routerAdapter{server: srv}

			runtime.GC()
			baseline := runtime.NumGoroutine()

			s, _ := newTestStream("GET", "/d")
			s.OnDetach = func() { panic("engine fault in OnDetach") }
			if err := adapter.HandleStream(context.Background(), s); err != nil {
				t.Fatalf("HandleStream: %v", err)
			}

			select {
			case <-released:
			case <-time.After(3 * time.Second):
				t.Fatal("the Context was not released after Detach's OnDetach panicked: " +
					"recoverAndRelease waits on a detachDone nobody closes")
			}
			deadline := time.Now().Add(3 * time.Second)
			for runtime.NumGoroutine() > baseline && time.Now().Before(deadline) {
				time.Sleep(5 * time.Millisecond)
			}
			if n := runtime.NumGoroutine(); n > baseline {
				t.Errorf("%d goroutines after the request, %d before: the release waiter is parked", n, baseline)
			}
			s.Release()
		})
	}
}

// TestDetachDoneStillReleasesAfterTheFix889 is the control of the test above:
// with no panic the release still waits for the done func Detach returned, and
// follows it.
func TestDetachDoneStillReleasesAfterTheFix889(t *testing.T) {
	srv := New(Config{})
	released := make(chan struct{}, 1)
	doneCh := make(chan func(), 1)
	srv.GET("/d", func(c *Context) error {
		c.OnRelease(func() { released <- struct{}{} })
		doneCh <- c.Detach()
		return nil
	})
	adapter := &routerAdapter{server: srv}
	s, _ := newTestStream("GET", "/d")
	defer s.Release()
	if err := adapter.HandleStream(context.Background(), s); err != nil {
		t.Fatal(err)
	}
	done := <-doneCh
	select {
	case <-released:
		t.Fatal("the Context was released before done was called")
	case <-time.After(100 * time.Millisecond):
	}
	done()
	select {
	case <-released:
	case <-time.After(3 * time.Second):
		t.Fatal("the Context was not released after done")
	}
}

// ---- from detach_panic_status_1774_test.go ----

// TestDetachThenPanicRecordsTheTakersStatus1774 pins celeris#1774: a handler
// that Detaches, hands done() to a goroutine and then panics. handlePanic wrote
// c.statusCode = 500 on the handler goroutine while the done func Detach
// returned read c.statusCode on the goroutine, for the metrics snapshot: a data
// race, and a status that depended on which ran first. A detached request's
// response is its taker's (celeris#852), so the status the collector records is
// the taker's snapshot, the status set before the panic.
//
// done is called well after the panic, so on the unfixed code the write has
// happened and the read follows it with no ordering between them: -race reports
// it, and without -race the recorded status is the 500 the panic wrote.
func TestDetachThenPanicRecordsTheTakersStatus1774(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		wantErrors uint64 // 5xx responses the collector counts
	}{
		{"taker 200", 200, 0},
		{"taker 404", 404, 0},
		{"taker 503", 503, 1}, // control: a 5xx taker snapshot is still counted
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := New(Config{})
			got := make(chan int, 1)
			srv.GET("/d", func(c *Context) error {
				// OnRelease runs in the release goroutine, after done() closed
				// detachDone: it reads the snapshot the collector's status comes
				// from, in the order the metrics goroutine reads it.
				c.OnRelease(func() {
					if snap := c.detachSnap; snap != nil {
						got <- snap.status
					} else {
						got <- -1
					}
				})
				c.Status(tc.status)
				done := c.Detach()
				go func() {
					time.Sleep(100 * time.Millisecond)
					done()
				}()
				panic("panic after Detach")
			})
			adapter := &routerAdapter{server: srv}
			s, _ := newTestStream("GET", "/d")
			defer s.Release()
			if err := adapter.HandleStream(context.Background(), s); err != nil {
				t.Fatalf("HandleStream: %v", err)
			}
			snap := waitRecorded1774(t, srv, 1)
			select {
			case st := <-got:
				if st != tc.status {
					t.Errorf("the taker's snapshot holds status %d, want %d (handlePanic's 500 must not replace it)", st, tc.status)
				}
			case <-time.After(5 * time.Second):
				t.Error("the Context was not released")
			}
			if snap.ErrorsTotal != tc.wantErrors {
				t.Errorf("collector counted %d 5xx for a taker status of %d, want %d: "+
					"handlePanic's 500 must not reach a detached request's metrics",
					snap.ErrorsTotal, tc.status, tc.wantErrors)
			}
		})
	}
}

// TestPanicWithoutDetachStillRecords500x1774 is the control: a request that
// panics and did not Detach is recorded with the 500 handlePanic writes.
func TestPanicWithoutDetachStillRecords500x1774(t *testing.T) {
	srv := New(Config{})
	srv.GET("/p", func(c *Context) error {
		c.Status(200)
		panic("panic without Detach")
	})
	adapter := &routerAdapter{server: srv}
	s, _ := newTestStream("GET", "/p")
	defer s.Release()
	if err := adapter.HandleStream(context.Background(), s); err != nil {
		t.Fatalf("HandleStream: %v", err)
	}
	snap := waitRecorded1774(t, srv, 1)
	if snap.ErrorsTotal != 1 {
		t.Errorf("collector counted %d 5xx for a panic without Detach, want 1", snap.ErrorsTotal)
	}
}

func waitRecorded1774(t *testing.T, srv *Server, want uint64) observe.Snapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		// The collector counts a request before its error, and its latency
		// bucket last: once the buckets hold want, a snapshot taken after that
		// has the errors too.
		snap := srv.Collector().Snapshot()
		var recorded uint64
		for _, n := range snap.LatencyBuckets {
			recorded += n
		}
		if recorded >= want {
			return srv.Collector().Snapshot()
		}
		if time.Now().After(deadline) {
			t.Fatalf("the request was not recorded within 5 s (requests=%d)", snap.RequestsTotal)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// ---- from detach_write_inflight_rig_1577_test.go ----

// celeris#1577 through the real Context, StreamWriter and Detach, with the
// engine's part modelled (on every OS, no sockets): the handler takes its
// StreamWriter, starts a goroutine that writes numbered records flat out, and
// calls Detach, whose OnDetach does what the native engines' do: swap the write
// hook (an unlocked append before, a locked one after, both into one send
// buffer) and the error query in one H1State.SwapStreamHooks. A stale call of the
// old hook beside the guarded one would lose or repeat records and is reported by
// the race detector; the engine tests of the root package (linux) do this
// against the real engines.
func TestDetachWhileTheStreamWriterGoroutineWrites1577(t *testing.T) {
	for range 5 {
		detachRig1577(t)
	}
}

func detachRig1577(t *testing.T) {
	t.Helper()
	var mu sync.Mutex
	var buf []byte
	pre := func(b []byte) { buf = append(buf, b...) } // the engine's pre-Detach hook: no lock
	guarded := func(b []byte) {                       // after Detach: under the connection's lock
		mu.Lock()
		buf = append(buf, b...)
		mu.Unlock()
	}

	state := conn.NewH1State()
	state.OnDetach = func() {
		state.SwapStreamHooks(guarded, nil, true)
		state.Detached.Store(true)
	}
	var writes, preDetach, postDetach atomic.Int64
	handled := make(chan struct{})
	srv := New(Config{})
	srv.GET("/s", func(c *Context) error {
		defer close(handled)
		sw := c.StreamWriter()
		if err := sw.WriteHeader(200, nil); err != nil {
			return err
		}
		var stop atomic.Bool
		var detached atomic.Bool
		wdone := make(chan error, 1)
		go func() {
			var rec [8]byte
			for i := uint64(0); !stop.Load(); i++ {
				binary.BigEndian.PutUint64(rec[:], i)
				if _, err := sw.Write(rec[:]); err != nil {
					wdone <- err
					return
				}
				writes.Add(1)
				if detached.Load() {
					postDetach.Add(1)
				} else {
					preDetach.Add(1)
				}
			}
			wdone <- nil
		}()
		for writes.Load() < 200 {
			runtime.Gosched()
		}
		done := c.Detach()
		detached.Store(true)
		for post := writes.Load() + 500; writes.Load() < post; {
			runtime.Gosched()
		}
		stop.Store(true)
		if err := <-wdone; err != nil {
			t.Errorf("a write failed: %v", err)
		}
		_ = sw.Close()
		done()
		return nil
	})

	errc := make(chan error, 1)
	go func() {
		errc <- conn.ProcessH1(context.Background(), []byte("GET /s HTTP/1.1\r\nHost: x\r\n\r\n"), state,
			&routerAdapter{server: srv}, pre)
	}()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("ProcessH1: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the handler did not finish in 30 s")
	}
	<-handled

	mu.Lock()
	out := append([]byte(nil), buf...)
	mu.Unlock()
	head := bytes.Index(out, []byte("\r\n\r\n"))
	if head < 0 {
		t.Fatalf("no response head in %.60q", out)
	}
	out = out[head+4:]
	var want uint64
	for len(out) >= 5 && string(out[:3]) == "8\r\n" {
		if len(out) < 13 {
			t.Fatalf("a chunk is cut after %d records", want)
		}
		if got := binary.BigEndian.Uint64(out[3:11]); got != want {
			t.Fatalf("record %d arrived where record %d belongs (lost or repeated bytes)", got, want)
		}
		want++
		out = out[13:]
	}
	if string(out) != "0\r\n\r\n" {
		t.Fatalf("the stream does not end with the last chunk after %d records: %.30q", want, out)
	}
	if int64(want) != writes.Load() {
		t.Fatalf("%d records came out, the goroutine wrote %d", want, writes.Load())
	}
	if preDetach.Load() == 0 || postDetach.Load() == 0 {
		t.Errorf("the writes did not straddle Detach: %d before, %d after", preDetach.Load(), postDetach.Load())
	}
}

// ---- from done_close_1770_test.go ----

// celeris#1770, engine-free (conn.ProcessH1, the native HTTP/1 adapter): done
// ends a detached request's response (completeDetached), so a Close that comes
// after it, as `defer sw.Close(); defer done()` makes one, does nothing: only
// one of the two writes the end. The release is held in an OnRelease function,
// so that the Close comes after the completion and before the writer is
// refused. Meant for -race: the sleep, and nothing else, puts the Close after
// the completion, so a Close that read the response beside it is reported.
func TestCloseAfterDoneWritesNoSecondEnd1770(t *testing.T) {
	const end = "0\r\n\r\n"
	for _, kind := range []string{"bytes", "flush", "head-only"} {
		t.Run(kind, func(t *testing.T) {
			var mu sync.Mutex
			var out []byte
			write := func(b []byte) { mu.Lock(); defer mu.Unlock(); out = append(out, b...) }
			read := func() string { mu.Lock(); defer mu.Unlock(); return string(out) }
			release := make(chan struct{})
			closed := make(chan error, 1)
			srv := New(Config{})
			srv.GET("/d", func(c *Context) error {
				c.OnRelease(func() {
					select {
					case <-release:
					case <-time.After(5 * time.Second):
					}
				})
				done := c.Detach()
				sw := c.StreamWriter()
				switch kind {
				case "bytes":
					_, _ = sw.Write([]byte("hello"))
				case "flush":
					_ = sw.Flush()
				case "head-only":
					_ = sw.WriteHeader(200, nil)
				}
				go func() {
					done()
					time.Sleep(50 * time.Millisecond)
					closed <- sw.Close()
				}()
				return nil
			})
			state := conn.NewH1State()
			state.OnDetach = func() {
				state.UpdateWriteFn(write)
				state.Detached.Store(true)
			}
			_ = conn.ProcessH1(context.Background(), []byte("GET /d HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, write)
			defer close(release)
			select {
			case err := <-closed:
				if err != nil {
					t.Errorf("the Close after done = %v, want nil", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the Close after done did not return")
			}
			if got := read(); strings.Count(got, "\r\n"+end) != 1 || !strings.HasSuffix(got, end) {
				t.Errorf("want the response ended once; got %q", got)
			}
		})
	}
}

// ---- from done_complete_1770_test.go ----

// celeris#1770, engine-free (conn.ProcessH1, the native HTTP/1 adapter): a
// detached request's response that began and was not closed is completed once the
// handler has returned and done was called, and one that is cut is not ended: the
// connection is closed once its queued bytes have been sent (the idle deadline
// the engines sweep holds the close-when-sent mark).
func TestDoneCompletesABegunResponse1770(t *testing.T) {
	const whole, cut = "whole", "cut"
	cases := []struct {
		kind, want, tail string
	}{
		{"bytes", whole, "\r\n\r\n5\r\nhello\r\n0\r\n\r\n"},
		{"implicit", whole, "\r\n\r\n5\r\nhello\r\n0\r\n\r\n"},
		{"flush", whole, "\r\n\r\n0\r\n\r\n"},
		{"empty-write", whole, "\r\n\r\n0\r\n\r\n"},
		{"head-only", whole, "\r\n\r\n0\r\n\r\n"},
		{"interim", whole, "content-length: 0\r\nconnection: close\r\n\r\n"},
		{"closed", whole, "\r\n\r\n5\r\nhello\r\n0\r\n\r\n"},
		{"short", cut, "\r\n\r\n5\r\nhello\r\n"},
		{"handler-error", cut, "\r\n\r\n5\r\nhello\r\n"},
		{"handler-panic", cut, "\r\n\r\n5\r\nhello\r\n"},
		{"goroutine-panic", cut, "\r\n\r\n5\r\nhello\r\n"},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			srv := New(Config{})
			srv.GET("/d", func(c *Context) error {
				done := c.Detach()
				run := func() {
					defer done()
					sw := c.StreamWriter()
					switch tc.kind {
					case "implicit":
						_, _ = sw.Write([]byte("hello"))
						return
					case "flush":
						_ = sw.Flush()
						return
					case "empty-write":
						_, _ = sw.Write(nil)
						return
					case "head-only":
						_ = sw.WriteHeader(200, nil)
						return
					case "interim":
						_ = sw.WriteHeader(103, [][2]string{{"link", "</a.css>"}})
						return
					case "short":
						_ = sw.WriteHeader(200, [][2]string{{"content-length", "10"}})
					default:
						_ = sw.WriteHeader(200, nil)
					}
					_, _ = sw.Write([]byte("hello"))
					switch tc.kind {
					case "closed":
						_ = sw.Close()
					case "handler-panic", "goroutine-panic":
						panic("boom1770")
					}
				}
				switch tc.kind {
				case "handler-error":
					run() // done runs before the router sees the error
					return errors.New("late1770")
				case "goroutine-panic":
					finished := make(chan struct{})
					go func() {
						defer close(finished)
						defer func() { _ = recover() }()
						run()
					}()
					<-finished
					return nil
				}
				run()
				return nil
			})
			var mu sync.Mutex
			var out []byte
			write := func(b []byte) { mu.Lock(); defer mu.Unlock(); out = append(out, b...) }
			read := func() string { mu.Lock(); defer mu.Unlock(); return string(out) }
			state := conn.NewH1State()
			state.OnDetach = func() {
				state.UpdateWriteFn(write)
				state.Detached.Store(true)
			}
			_ = conn.ProcessH1(context.Background(), []byte("GET /d HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, write)
			// The completion runs on the goroutine that waits for done.
			ended := func() bool {
				s := read()
				return state.IdleDeadlineNs.Load() != 0 || strings.HasSuffix(s, "0\r\n\r\n") || strings.HasSuffix(s, "close\r\n\r\n")
			}
			for deadline := time.Now().Add(2 * time.Second); !ended() && time.Now().Before(deadline); time.Sleep(time.Millisecond) {
			}
			time.Sleep(20 * time.Millisecond)
			deadline := state.IdleDeadlineNs.Load()
			got, marked := read(), deadline == stream.IdleDeadlineCloseWhenSent
			// Whole or cut, a finished detached request is closed once what is
			// queued has been sent (celeris#1768); an expired deadline would
			// drop queued bytes after a second.
			if !marked {
				t.Errorf("idle deadline %d, want the close-when-sent mark", deadline)
			}
			outcome := "waiting"
			switch {
			case strings.HasSuffix(got, "0\r\n\r\n") || strings.HasSuffix(got, "close\r\n\r\n"):
				outcome = whole
			case marked:
				outcome = cut
			}
			t.Logf("DONERIG %s: %s %q", tc.kind, outcome, got)
			if outcome != tc.want || !strings.HasSuffix(got, tc.tail) {
				t.Errorf("outcome %s, want %s with the bytes ending %q; got %q", outcome, tc.want, tc.tail, got)
			}
		})
	}
}

// ---- from done_tohandler_1770_test.go ----

// celeris#1770: a detached response ends when done was called and the handler
// returned. Under ToHandler too: a writer call made after both answers
// ErrStreamEnded and sends nothing, as on the std engine.
//
// The goroutine calls done only once ToHandler has marked the return (bounded:
// if it never marks it, done is called anyway and the writes show what that
// does), and writes at once, while ServeHTTP may still be waking up.
func TestToHandlerDoneAfterTheReturnRefusesWriters1770(t *testing.T) {
	type result struct{ header, write, flush error }
	for _, proto := range []string{"h1", "h2c"} {
		for _, writer := range []string{"used", "unused"} {
			t.Run(proto+"/"+writer, func(t *testing.T) {
				results := make(chan result, 1)
				url, client := serveToHandler1770(t, proto, func(c *Context) error {
					done := c.Detach()
					snap := c.detachSnap
					sw := c.StreamWriter()
					if writer == "used" {
						if _, err := sw.Write([]byte("early;")); err != nil {
							return err
						}
					}
					go func() {
						for end := time.Now().Add(2 * time.Second); !snap.returned.Load() && time.Now().Before(end); {
							time.Sleep(100 * time.Microsecond)
						}
						done()
						var r result
						r.header = sw.WriteHeader(201, nil)
						_, r.write = sw.Write([]byte("LATE"))
						r.flush = sw.Flush()
						results <- r
					}()
					return nil
				})
				want := ""
				if writer == "used" {
					want = "early;"
				}
				for i := range 10 {
					// The response is judged after the calls: a write that was
					// not refused can also be cut by ServeHTTP's return, and
					// then the client's error is the lesser news.
					status, body, err := get1770(client, url)
					r := <-results
					for call, err := range map[string]error{"WriteHeader": r.header, "Write": r.write, "Flush": r.flush} {
						if !errors.Is(err, ErrStreamEnded) {
							t.Errorf("request %d: %s after done, the handler returned: %v; want ErrStreamEnded", i, call, err)
						}
					}
					if err != nil || status != http.StatusOK || body != want {
						t.Errorf("request %d: got %d %q, %v; want 200 %q", i, status, body, err, want)
					}
					if t.Failed() {
						return
					}
				}
			})
		}
	}
}

// The other order keeps its answer: what the handler itself writes after its
// own done, before it returns, is sent.
func TestToHandlerWritesAfterDoneBeforeTheReturnAreSent1770(t *testing.T) {
	for _, proto := range []string{"h1", "h2c"} {
		t.Run(proto, func(t *testing.T) {
			results := make(chan error, 1)
			url, client := serveToHandler1770(t, proto, func(c *Context) error {
				done := c.Detach()
				sw := c.StreamWriter()
				done()
				_, err := sw.Write([]byte("own;"))
				results <- errors.Join(err, sw.Flush())
				return nil
			})
			status, body, getErr := get1770(client, url)
			if err := <-results; err != nil {
				t.Errorf("the handler's write after its own done: %v", err)
			}
			if getErr != nil || status != http.StatusOK || body != "own;" {
				t.Errorf("got %d %q, %v; want 200 \"own;\"", status, body, getErr)
			}
		})
	}
}

func serveToHandler1770(t *testing.T, proto string, h HandlerFunc) (string, *http.Client) {
	t.Helper()
	var protocols http.Protocols
	if proto == "h2c" {
		protocols.SetUnencryptedHTTP2(true)
	} else {
		protocols.SetHTTP1(true)
	}
	srv := httptest.NewUnstartedServer(ToHandler(h))
	srv.Config.Protocols = &protocols
	srv.Start()
	t.Cleanup(srv.Close)
	tr := &http.Transport{Protocols: &protocols}
	t.Cleanup(tr.CloseIdleConnections)
	return srv.URL, &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func get1770(client *http.Client, url string) (int, string, error) {
	resp, err := client.Get(url)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

// ---- from head_release_1770_test.go ----

// heldRec1770 is a streamer that keeps the headers of every head it is handed,
// reading the list it is given, as an engine's head writer does. Safe for the
// concurrent use of the tests below.
type heldRec1770 struct {
	mu    sync.Mutex
	heads [][][2]string
}

func (r *heldRec1770) head(headers [][2]string) {
	h := slices.Clone(headers)
	r.mu.Lock()
	defer r.mu.Unlock()
	r.heads = append(r.heads, h)
}

func (r *heldRec1770) WriteResponse(_ *stream.Stream, _ int, headers [][2]string, _ []byte) error {
	r.head(headers)
	return nil
}

func (r *heldRec1770) WriteHeader(_ *stream.Stream, _ int, headers [][2]string) error {
	r.head(headers)
	return nil
}

func (r *heldRec1770) Write(*stream.Stream, []byte) error { return nil }
func (r *heldRec1770) Flush(*stream.Stream) error         { return nil }
func (r *heldRec1770) Close(*stream.Stream) error         { return nil }

// A handler returns without Detach while a goroutine of its is writing the head
// of its StreamWriter: documented misuse, which must stay harmless. The release
// waits for the head's copy of the Context's headers, so there is no data race
// (run with -race), and the head carries this request's headers or nothing is
// sent (celeris#1770, #1789).
func TestStreamHeadBesideRelease1770(t *testing.T) {
	for _, first := range []string{"writeheader", "write"} {
		t.Run(first, func(t *testing.T) {
			for i := range 300 {
				s, _ := newTestStream("GET", "/")
				rec := &heldRec1770{}
				s.ResponseWriter = rec
				c := acquireContext(s)
				id := strconv.Itoa(i)
				c.SetHeader("x-req", id)
				sw := c.StreamWriter()
				done := make(chan struct{})
				go func() {
					defer close(done)
					if first == "writeheader" {
						_ = sw.WriteHeader(200, nil)
					} else {
						_, _ = sw.Write([]byte("x"))
					}
				}()
				releaseContext(c)
				<-done
				for _, h := range rec.heads {
					if len(h) != 1 || h[0] != [2]string{"x-req", id} {
						t.Fatalf("request %d: a head with %v", i, h)
					}
				}
				s.Release()
			}
		})
	}
}

// The release of a detached request drops the copy of its response headers: the
// Context's next request sends none of them.
func TestDetachHeaderCopyDroppedAtRelease1770(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	rec := &heldRec1770{}
	s.ResponseWriter = rec
	c := acquireContext(s)
	c.SetHeader("x-first", "1")
	done := c.Detach()
	done()
	releaseContext(c)
	if c.detachSnap != nil {
		t.Fatalf("the released Context keeps the snapshot %+v", c.detachSnap)
	}
	if h := c.headHeaders(); len(h) != 0 {
		t.Fatalf("the released Context still has headers for a head: %v", h)
	}
}

// done is called while a Close of the response is already running on another
// goroutine: the completion waits for it, so the Context is not released under
// the Close, and the end is written once.
func TestCloseRunningAtDoneWritesOneEnd1770(t *testing.T) {
	const end = "0\r\n\r\n"
	var mu sync.Mutex
	var out []byte
	var endWritten atomic.Bool
	write := func(b []byte) {
		mu.Lock()
		out = append(out, b...)
		mu.Unlock()
		if string(b) == end {
			time.Sleep(200 * time.Millisecond) // the Close stays inside its write
			endWritten.Store(true)
		}
	}
	read := func() string { mu.Lock(); defer mu.Unlock(); return string(out) }
	released := make(chan bool, 1) // whether the Close had written the end
	closed := make(chan error, 1)
	srv := New(Config{})
	srv.GET("/d", func(c *Context) error {
		c.OnRelease(func() { released <- endWritten.Load() })
		done := c.Detach()
		sw := c.StreamWriter()
		_, _ = sw.Write([]byte("hello"))
		go func() { closed <- sw.Close() }()
		go func() {
			time.Sleep(50 * time.Millisecond)
			done()
		}()
		return nil
	})
	state := conn.NewH1State()
	state.OnDetach = func() {
		state.UpdateWriteFn(write)
		state.Detached.Store(true)
	}
	_ = conn.ProcessH1(context.Background(), []byte("GET /d HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, write)
	select {
	case err := <-closed:
		if err != nil {
			t.Errorf("Close = %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
	select {
	case after := <-released:
		if !after {
			t.Error("the Context was released while the Close was still writing the end: the completion did not wait for it")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the Context was not released")
	}
	if got := read(); strings.Count(got, "\r\n"+end) != 1 || !strings.HasSuffix(got, end) {
		t.Errorf("want the response ended once; got %q", got)
	}
}

// ---- from hijack_after_detach_936_test.go ----

// celeris#936 (the residual of #1105): nothing refused Context.Hijack after
// Context.Detach. After Detach the engine's dispatch goroutine no longer holds
// the connection's lock across the handler, so the hijack's close of the
// descriptor runs against flushes and re-arms that rely on that lock. A
// detached stream is the middleware's (a WebSocket or SSE writer's) and a
// hijacked connection is the caller's: it cannot be both, so the second
// takeover is refused and the connection stays as Detach left it.

// TestHijackAfterDetachIsRefused: Detach, then Hijack, on a writer that could
// hijack. The engine must not be asked, and no connection comes back.
func TestHijackAfterDetachIsRefused(t *testing.T) {
	c, w, _ := newHijackDetachContext(t)
	done := c.Detach()
	defer done()

	conn, err := c.Hijack()
	if conn != nil {
		_ = conn.Close()
	}
	if !errors.Is(err, ErrHijackAfterDetach) {
		t.Errorf("Hijack after Detach = (conn %v, %v), want ErrHijackAfterDetach", conn != nil, err)
	}
	if got := w.hijacks.Load(); got != 0 {
		t.Errorf("the engine's Hijack ran %d times after Detach, want 0", got)
	}
	if c.hijacked {
		t.Error("the Context is marked hijacked after a refused Hijack")
	}
}

// TestHijackWithoutDetachStillSucceeds is the control: the same Context and
// writer, no Detach.
func TestHijackWithoutDetachStillSucceeds(t *testing.T) {
	c, w, _ := newHijackDetachContext(t)
	conn, err := c.Hijack()
	if err != nil {
		t.Fatalf("Hijack: %v", err)
	}
	_ = conn.Close()
	if got := w.hijacks.Load(); got != 1 {
		t.Errorf("the engine's Hijack ran %d times, want 1", got)
	}
}

// ---- from hijack_detach_noop_855_test.go ----

// hijackDetachWriter is a stream.ResponseWriter that can be hijacked and is
// told when a stream detaches, and counts both, so a test sees which of the
// engine's hooks Context.Detach reached.
type hijackDetachWriter struct {
	hijacks        atomic.Int32
	streamDetaches atomic.Int32
}

func (*hijackDetachWriter) WriteResponse(*stream.Stream, int, [][2]string, []byte) error {
	return nil
}

func (w *hijackDetachWriter) Hijack(*stream.Stream) (net.Conn, error) {
	w.hijacks.Add(1)
	a, b := net.Pipe()
	_ = b.Close()
	return a, nil
}

func (w *hijackDetachWriter) StreamDetached() { w.streamDetaches.Add(1) }

func newHijackDetachContext(t *testing.T) (*Context, *hijackDetachWriter, *atomic.Int32) {
	t.Helper()
	s := stream.NewStream(1)
	s.Headers = append(s.Headers,
		[2]string{":method", "GET"},
		[2]string{":path", "/"},
		[2]string{":scheme", "http"},
		[2]string{":authority", "localhost"},
	)
	w := &hijackDetachWriter{}
	s.ResponseWriter = w
	var onDetach atomic.Int32
	s.OnDetach = func() { onDetach.Add(1) }
	return acquireContext(s), w, &onDetach
}

// TestDetachAfterHijackIsLeftToTheCaller pins that Context.Detach after a
// successful Context.Hijack does not reach the engine: the connection is the
// caller's, and the engine has let go of its state for it. On epoll the
// OnDetach hook of a hijacked connection dereferenced the connection state the
// hijack had released and panicked (PR #1004 review, #889 item 35).
func TestDetachAfterHijackIsLeftToTheCaller(t *testing.T) {
	c, w, onDetach := newHijackDetachContext(t)
	conn, err := c.Hijack()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	done := c.Detach()
	if got := onDetach.Load(); got != 0 {
		t.Errorf("OnDetach ran %d times after a Hijack, want 0", got)
	}
	if got := w.streamDetaches.Load(); got != 0 {
		t.Errorf("StreamDetached ran %d times after a Hijack, want 0", got)
	}
	if !c.detached {
		t.Error("Detach after a Hijack must still keep the Context out of the pool until done is called")
	}
	done()
}

// TestDetachWithoutHijackStillReachesTheEngine is the control of the test
// above: the same Context and writer, no Hijack, and both hooks run once.
func TestDetachWithoutHijackStillReachesTheEngine(t *testing.T) {
	c, w, onDetach := newHijackDetachContext(t)
	done := c.Detach()
	if got := onDetach.Load(); got != 1 {
		t.Errorf("OnDetach ran %d times without a Hijack, want 1", got)
	}
	if got := w.streamDetaches.Load(); got != 1 {
		t.Errorf("StreamDetached ran %d times without a Hijack, want 1", got)
	}
	done()
}

// TestHijackedMarkDoesNotOutliveTheUse pins that a Context reused for the next
// request on its connection starts that request not hijacked: its Detach must
// reach the engine.
func TestHijackedMarkDoesNotOutliveTheUse(t *testing.T) {
	c, _, _ := newHijackDetachContext(t)
	conn, err := c.Hijack()
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	// A keep-alive H1 stream caches its Context: the release resets it and the
	// next request on the stream takes it again.
	c.stream.CachedCtx = c
	releaseContext(c)

	s2 := stream.NewStream(3)
	s2.Headers = append(s2.Headers,
		[2]string{":method", "GET"},
		[2]string{":path", "/"},
		[2]string{":scheme", "http"},
		[2]string{":authority", "localhost"},
	)
	w2 := &hijackDetachWriter{}
	s2.ResponseWriter = w2
	var onDetach atomic.Int32
	s2.OnDetach = func() { onDetach.Add(1) }
	s2.CachedCtx = c
	c2 := acquireContext(s2)
	if c2 != c {
		t.Fatal("the cached Context was not reused: the test does not exercise a reused Context")
	}
	done := c2.Detach()
	if got := onDetach.Load(); got != 1 {
		t.Errorf("OnDetach ran %d times on the reused Context, want 1: the hijacked mark outlived the request", got)
	}
	if got := w2.streamDetaches.Load(); got != 1 {
		t.Errorf("StreamDetached ran %d times on the reused Context, want 1", got)
	}
	done()
}

// ---- from second_head_rig_1770_test.go ----

// celeris#1770, engine-free (conn.ProcessH1 with an in-process H1State, the native
// HTTP/1 adapter, no socket): a second final head on a StreamWriter sends nothing and
// returns nil; 103 then 200 sends both; a 103 after the final head sends nothing.
// Passes on the fix; on main the second head's bytes are in the output.
func TestSecondHeadNativeH1Rig1770(t *testing.T) {
	cases := []struct {
		kind  string
		heads int
		bad   string
	}{
		{"final", 1, "x-second"},
		{"interim", 2, ""},
		{"late", 1, "x-late"},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			srv := New(Config{})
			var rets []error
			srv.GET("/sh", func(c *Context) error {
				sw := c.StreamWriter()
				switch tc.kind {
				case "final":
					rets = append(rets, sw.WriteHeader(200, [][2]string{{"x-first", "1"}}), sw.WriteHeader(201, [][2]string{{"x-second", "2"}}))
				case "interim":
					rets = append(rets, sw.WriteHeader(103, [][2]string{{"link", "</a.css>"}}), sw.WriteHeader(200, [][2]string{{"x-first", "1"}}))
				case "late":
					rets = append(rets, sw.WriteHeader(200, [][2]string{{"x-first", "1"}}), sw.WriteHeader(103, [][2]string{{"x-late", "3"}}))
				}
				_, _ = sw.Write([]byte("body"))
				return sw.Close()
			})
			adapter := &routerAdapter{server: srv}
			state := conn.NewH1State()
			var out []byte
			if err := conn.ProcessH1(context.Background(), []byte("GET /sh HTTP/1.1\r\nHost: x\r\n\r\n"), state, adapter, func(b []byte) { out = append(out, b...) }); err != nil {
				t.Fatalf("ProcessH1: %v", err)
			}
			raw := string(out)
			if n := strings.Count(raw, "HTTP/1.1 "); n != tc.heads {
				t.Errorf("%d status lines, want %d: %q", n, tc.heads, raw)
			}
			if tc.bad != "" && strings.Contains(strings.ToLower(raw), tc.bad) {
				t.Errorf("%s is on the wire: %q", tc.bad, raw)
			}
			for i, err := range rets {
				if err != nil {
					t.Errorf("WriteHeader #%d returned %v, want nil", i+1, err)
				}
			}
			if !strings.Contains(raw, "4\r\nbody\r\n0\r\n\r\n") {
				t.Errorf("the chunked body is malformed: %q", raw)
			}
		})
	}
}

// ---- from upgrade_answer_guard_1770_test.go ----

// celeris#1770 with celeris#1766: the empty answer that Close, done and the
// handler's return give a response that never began does not go onto a
// connection that UpgradeWebSocket took and Detach handed over. Without Detach no
// 101 can have been written, so the client still gets the ordinary answer.
// Engine-free: conn.ProcessH1, the native HTTP/1 adapter.
func TestNoAnswerOnAnUpgradedConnection1770(t *testing.T) {
	cases := []struct {
		name     string
		detach   bool
		takeLast bool // take the writer after Detach, not before the upgrade
		closeIt  bool
		flush    bool
		write    bool
		answered bool
	}{
		{name: "detached/close", detach: true, takeLast: true, closeIt: true},
		{name: "detached/done", detach: true, takeLast: true},
		{name: "detached/flush-done", detach: true, takeLast: true, flush: true},
		{name: "detached/write-done", detach: true, takeLast: true, write: true},
		{name: "taken-before-upgrade/done", detach: true},
		{name: "not-detached/close", closeIt: true, answered: true},
		{name: "not-detached/return", answered: true},
	}
	for _, tc := range cases {
		for _, method := range []string{"GET", "HEAD"} {
			t.Run(tc.name+"/"+method, func(t *testing.T) {
				srv := New(Config{})
				upgraded := false
				h := func(c *Context) error {
					var sw *StreamWriter
					if !tc.takeLast {
						sw = c.StreamWriter()
					}
					upgraded = c.UpgradeWebSocket(func([]byte) {})
					var done func()
					if tc.detach {
						done = c.Detach()
					}
					if tc.takeLast {
						sw = c.StreamWriter()
					}
					if tc.flush {
						if err := sw.Flush(); err != nil {
							return err
						}
					}
					if tc.write {
						if _, err := sw.Write([]byte("x")); err != nil {
							return err
						}
					}
					if tc.closeIt {
						if err := sw.Close(); err != nil {
							return err
						}
					}
					if done != nil {
						done()
					}
					return nil
				}
				srv.GET("/u", h)
				srv.HEAD("/u", h)
				state := conn.NewH1State()
				var out []byte
				write := func(b []byte) { out = append(out, b...) }
				// As an engine's OnDetach does: the response adapter moves to the
				// detached side of its connection.
				state.OnDetach = func() { state.UpdateWriteFn(write) }
				// A detached connection may ask to be closed; only the bytes matter here.
				_ = conn.ProcessH1(context.Background(), []byte(method+" /u HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, write)
				if !upgraded {
					t.Fatal("UpgradeWebSocket refused: the case shows nothing")
				}
				time.Sleep(20 * time.Millisecond) // the completion after done runs on its own goroutine
				if strings.HasSuffix(string(out), "\r\n0\r\n\r\n") {
					t.Errorf("a last chunk on the upgraded connection: %q", out)
				}
				if got := strings.Contains(string(out), "HTTP/1.1 "); got != tc.answered {
					t.Errorf("an HTTP answer on the connection: %v, want %v; bytes %q", got, tc.answered, out)
				}
			})
		}
	}
}

// ---- from upgrade_guard_1770_test.go ----

// celeris#1770: no implicit head goes onto an upgraded (WebSocket) connection, onto
// a response written whole, or onto one that is not the writer's; a writer on a
// fresh request still sends it. Engine-free: a recording Streamer.
func TestImplicitHeadGuard1770(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T, c *Context) *StreamWriter
		want string
	}{
		{"fresh-request", func(t *testing.T, c *Context) *StreamWriter { return c.StreamWriter() }, "WriteHeader 200|Write x|Flush"},
		{"writer-before-upgrade", func(t *testing.T, c *Context) *StreamWriter {
			sw := c.StreamWriter()
			if !c.UpgradeWebSocket(func([]byte) {}) {
				t.Fatal("UpgradeWebSocket refused")
			}
			return sw
		}, "Write x|Flush"},
		{"writer-after-upgrade", func(t *testing.T, c *Context) *StreamWriter {
			if !c.UpgradeWebSocket(func([]byte) {}) {
				t.Fatal("UpgradeWebSocket refused")
			}
			return c.StreamWriter()
		}, "Write x|Flush"},
		{"writer-after-whole-response", func(t *testing.T, c *Context) *StreamWriter {
			if err := c.String(200, "whole"); err != nil {
				t.Fatal(err)
			}
			return c.StreamWriter()
		}, ""}, // born closed (celeris#1766): nothing reaches the engine
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingStreamer835{}
			s := newKeptStream(rec)
			s.OnWSUpgrade = func(func([]byte)) {}
			defer s.Release()
			c := acquireContext(s)
			sw := tc.run(t, c)
			if sw == nil {
				t.Fatal("no StreamWriter")
			}
			rec.streamed = nil // only what the first Write and Flush send
			if _, err := sw.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			if err := sw.Flush(); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(rec.streamed, "|"); got != tc.want {
				t.Errorf("sent %q, want %q", got, tc.want)
			}
			releaseContext(c)
		})
	}
}

// ---- from upgrade_nodetach_stale_1775_test.go ----

// celeris#1775: a handler that calls UpgradeWebSocket and returns without
// Detach used to leave the delivery callback (and the rest of the WebSocket
// state) on the connection's H1State. A later request on the same keep-alive
// connection that detached without a WebSocket sink (an SSE handler) had its
// client's bytes delivered to the stale callback instead of getting the close
// verdict. The engine-free rig: conn.ProcessH1 with an in-process H1State, no
// socket (the engine cells are in internal/wsstale1775test); runs on every
// platform.

// rig1775 is one in-process connection.
type rig1775 struct {
	state *conn.H1State
	srv   *Server
	out   []byte

	mu     sync.Mutex
	got    []byte
	calls  int
	errs   int
	closes int
}

func (r *rig1775) deliver(b []byte) {
	r.mu.Lock()
	r.got = append(r.got, b...)
	r.calls++
	r.mu.Unlock()
}

func (r *rig1775) snapshot() (calls int, got []byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls, append([]byte(nil), r.got...)
}

// install makes all four calls a WebSocket handler can make. The websocket
// middleware makes UpgradeWebSocket and SetWSErrorHandler before Detach and the
// two others after it.
func (r *rig1775) install(c *Context) bool {
	if !c.UpgradeWebSocket(r.deliver) {
		return false
	}
	c.SetWSErrorHandler(func(error) { r.mu.Lock(); r.errs++; r.mu.Unlock() })
	c.SetWSIdleDeadline(time.Now().Add(time.Hour).UnixNano())
	c.SetWSDetachClose(func() { r.mu.Lock(); r.closes++; r.mu.Unlock() })
	return true
}

// newRig1775 registers /sse (an SSE-style handler that detaches); the caller
// registers /ws, the handler under test.
func newRig1775(t *testing.T) *rig1775 {
	t.Helper()
	r := &rig1775{}
	r.srv = New(Config{})
	r.srv.GET("/sse", func(c *Context) error {
		_ = c.Detach()
		return nil
	})
	r.state = conn.NewH1State()
	r.state.OnDetach = func() { r.state.Detached.Store(true) }
	return r
}

func (r *rig1775) feed(data string) error {
	adapter := &routerAdapter{server: r.srv}
	return conn.ProcessH1(context.Background(), []byte(data), r.state, adapter, func(b []byte) { r.out = append(r.out, b...) })
}

// wsFields names every piece of per-request WebSocket state on the H1State
// that is set, from what the four calls installed.
func wsFields1775(s *conn.H1State) []string {
	var set []string
	add := func(name string, on bool) {
		if on {
			set = append(set, name)
		}
	}
	add("WSDataDelivery", s.WSDataDelivery != nil)
	add("OnError", s.OnError != nil)
	add("OnDetachClose", s.OnDetachClose != nil)
	add("WSReady", s.WSReady.Load())
	add("IdleDeadlineNs", s.IdleDeadlineNs.Load() != 0)
	add("RawWriteFn", s.RawWriteFn != nil)
	add("PauseRecv", s.PauseRecv != nil)
	add("ResumeRecv", s.ResumeRecv != nil)
	return set
}

const post1775 = "POSTDETACH-BYTES\r\n\r\n"

// TestStaleWSCallbackRig1775: after the fix the earlier callback is never
// called, every WebSocket field is cleared, and the detached request without a
// WebSocket sink gets the control's outcome: the close verdict from ProcessH1
// and nothing written.
func TestStaleWSCallbackRig1775(t *testing.T) {
	rows := []struct {
		name string
		h    func(r *rig1775) HandlerFunc
	}{
		{"string-200", func(r *rig1775) HandlerFunc {
			return func(c *Context) error {
				if !r.install(c) {
					return c.String(501, "no WS")
				}
				return c.String(200, "first")
			}
		}},
		{"empty-return", func(r *rig1775) HandlerFunc {
			return func(c *Context) error {
				r.install(c)
				return nil
			}
		}},
		{"blob", func(r *rig1775) HandlerFunc {
			return func(c *Context) error {
				r.install(c)
				return c.Blob(200, "text/plain", []byte("blob"))
			}
		}},
		{"nocontent", func(r *rig1775) HandlerFunc {
			return func(c *Context) error {
				r.install(c)
				return c.NoContent(204)
			}
		}},
		{"respond", func(r *rig1775) HandlerFunc {
			return func(c *Context) error {
				r.install(c)
				return c.Respond(200, "respond")
			}
		}},
		{"error-return", func(r *rig1775) HandlerFunc {
			return func(c *Context) error {
				r.install(c)
				return errors.New("error after upgrade")
			}
		}},
		{"panic", func(r *rig1775) HandlerFunc {
			return func(c *Context) error {
				r.install(c)
				panic("panic after upgrade")
			}
		}},
		{"upgrade-only", func(r *rig1775) HandlerFunc {
			// Only UpgradeWebSocket, none of the SetWS* calls.
			return func(c *Context) error {
				c.UpgradeWebSocket(r.deliver)
				return c.String(200, "first")
			}
		}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			r := newRig1775(t)
			r.srv.GET("/ws", row.h(r))
			if err := r.feed("GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				t.Fatalf("request 1: %v", err)
			}
			if !strings.HasPrefix(string(r.out), "HTTP/1.1 ") || strings.HasPrefix(string(r.out), "HTTP/1.1 101") {
				t.Errorf("request 1 did not get an ordinary HTTP answer: %q", r.out)
			}
			if set := wsFields1775(r.state); len(set) != 0 {
				t.Errorf("WebSocket state left on the connection after the request ended without Detach: %v", set)
			}
			r.out = nil
			if err := r.feed("GET /sse HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				t.Fatalf("request 2: %v", err)
			}
			if !r.state.Detached.Load() {
				t.Fatal("request 2 did not detach: the rig is wrong")
			}
			r.out = nil
			err := r.feed(post1775)
			if err == nil || !strings.Contains(err.Error(), "connection close") {
				t.Errorf("the bytes after the detach: ProcessH1 returned %v, want the connection-close verdict", err)
			}
			if calls, got := r.snapshot(); calls != 0 {
				t.Errorf("the stale delivery callback was called %d time(s) with %q, want 0", calls, got)
			}
			if len(r.out) != 0 {
				t.Errorf("the server wrote %q on the detached connection, want nothing", r.out)
			}
		})
	}
}

// The control: request 2 alone on a fresh connection (no request 1). Unchanged
// by the fix.
func TestStaleWSCallbackRigControl1775(t *testing.T) {
	r := newRig1775(t)
	if err := r.feed("GET /sse HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 2: %v", err)
	}
	r.out = nil
	err := r.feed(post1775)
	if err == nil || !strings.Contains(err.Error(), "connection close") {
		t.Errorf("control: ProcessH1 returned %v, want the connection-close verdict", err)
	}
	if calls, _ := r.snapshot(); calls != 0 || len(r.out) != 0 {
		t.Errorf("control: callback calls %d, bytes written %q; want 0 and nothing", calls, r.out)
	}
}

// A request that did not upgrade is unchanged from main: the clear does not
// run for it, so the state a non-WebSocket middleware set on the connection
// stays (the three SetWS calls on a request that never upgraded, then returns).
// The requests are one that keeps the Context plain and one that marks it
// extended (c.Set), so that a clear tied to either is seen. Not a statement that
// this is right: it is a related open case, outside celeris#1775 (a request that
// installs this state and never detaches leaves it on the connection too).
func TestNonUpgradedRequestKeepsConnState1775(t *testing.T) {
	for _, row := range []struct {
		name     string
		extended bool
	}{{"plain", false}, {"extended", true}} {
		t.Run(row.name, func(t *testing.T) {
			r := newRig1775(t)
			r.srv.GET("/ws", func(c *Context) error {
				if row.extended {
					c.Set("k", "v")
				}
				c.SetWSErrorHandler(func(error) {})
				c.SetWSIdleDeadline(time.Now().Add(time.Hour).UnixNano())
				c.SetWSDetachClose(func() {})
				return c.String(200, "plain")
			})
			if err := r.feed("GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				t.Fatalf("request 1: %v", err)
			}
			got := strings.Join(wsFields1775(r.state), " ")
			if want := "OnError OnDetachClose WSReady IdleDeadlineNs"; got != want {
				t.Errorf("a request that did not upgrade: fields set after it %q, want %q (unchanged from main: the clear does not run)", got, want)
			}
		})
	}
}

// UpgradeWebSocket(nil) keeps main's behaviour: it sets the delivery to nil and
// touches nothing else, mid-request. It passes on main.
func TestUpgradeWebSocketNilTouchesOnlyDelivery1775(t *testing.T) {
	r := newRig1775(t)
	var inside string
	var ok bool
	r.srv.GET("/ws", func(c *Context) error {
		if !r.install(c) {
			return c.String(501, "no WS")
		}
		ok = c.UpgradeWebSocket(nil)
		inside = strings.Join(wsFields1775(r.state), " ")
		return c.String(200, "first")
	})
	if err := r.feed("GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 1: %v", err)
	}
	if !ok {
		t.Error("UpgradeWebSocket(nil) returned false, want true")
	}
	if want := "OnError OnDetachClose WSReady IdleDeadlineNs"; inside != want {
		t.Errorf("state right after UpgradeWebSocket(nil): %q, want %q (only the delivery removed)", inside, want)
	}
}

// The clear covers a handler installed by an earlier request on the same
// connection: request 1 sets it without upgrading, request 2 upgrades and does
// not Detach. Fails on main.
func TestUpgradeWithoutDetachClearsEarlierHandler1775(t *testing.T) {
	r := newRig1775(t)
	r.srv.GET("/first", func(c *Context) error {
		c.SetWSErrorHandler(func(error) {})
		return c.String(200, "first")
	})
	r.srv.GET("/up", func(c *Context) error {
		c.UpgradeWebSocket(r.deliver)
		return c.String(200, "up")
	})
	if err := r.feed("GET /first HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 1: %v", err)
	}
	if got := strings.Join(wsFields1775(r.state), " "); got != "OnError" {
		t.Fatalf("state after request 1: %q, want OnError", got)
	}
	if err := r.feed("GET /up HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 2: %v", err)
	}
	if set := wsFields1775(r.state); len(set) != 0 {
		t.Errorf("WebSocket state after the upgraded request that did not Detach: %v, want none", set)
	}
}

// Two requests in a row on one connection upgrade and do not Detach: each one
// is cleared at its end (the Context is reused, so the second must register the
// clear again). Fails on main.
func TestStaleUpgradeTwiceOnOneConn1775(t *testing.T) {
	r := newRig1775(t)
	r.srv.GET("/ws", func(c *Context) error {
		r.install(c)
		return c.String(200, "first")
	})
	for n := 1; n <= 2; n++ {
		if err := r.feed("GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Fatalf("request %d: %v", n, err)
		}
		if set := wsFields1775(r.state); len(set) != 0 {
			t.Errorf("after request %d: WebSocket state left: %v", n, set)
		}
	}
}

// A live WebSocket (upgraded and detached) is not touched when its Context is
// released: the state stays, and the bytes reach the sink.
func TestLiveWebSocketNotCleared1775(t *testing.T) {
	released := make(chan struct{})
	var once sync.Once
	r := newRig1775(t)
	r.srv.GET("/ws", func(c *Context) error {
		r.install(c)
		done := c.Detach()
		c.OnRelease(func() { once.Do(func() { close(released) }) })
		go done() // the goroutine of a detached handler ends: the Context is released
		return nil
	})
	if err := r.feed("GET /ws HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 1: %v", err)
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the detached Context was not released")
	}
	time.Sleep(100 * time.Millisecond) // reset runs the clear, if it were made, after the hooks
	set := strings.Join(wsFields1775(r.state), " ")
	if want := "WSDataDelivery OnError OnDetachClose WSReady IdleDeadlineNs"; set != want {
		t.Errorf("live WebSocket state after its Context was released: %q, want %q", set, want)
	}
	if err := r.feed("\x81\x03abc"); err != nil {
		t.Fatalf("bytes of a live WebSocket: %v", err)
	}
	if calls, got := r.snapshot(); calls != 1 || string(got) != "\x81\x03abc" {
		t.Errorf("the live sink got %d call(s), %q; want 1, the frame", calls, got)
	}
}

// The second, legitimate upgrade after a stale one: request 1 upgrades and
// returns without Detach (callback A, cleared at its end); request 2 on the
// same connection upgrades with callback B AND detaches. B receives the bytes,
// A never does.
func TestSecondUpgradeAfterStaleOneDelivers1775(t *testing.T) {
	r := newRig1775(t)
	var mu sync.Mutex
	var gotA, gotB []byte
	callsA, callsB := 0, 0
	released := make(chan struct{})
	var once sync.Once
	r.srv.GET("/stale", func(c *Context) error {
		if !c.UpgradeWebSocket(func(b []byte) { mu.Lock(); gotA = append(gotA, b...); callsA++; mu.Unlock() }) {
			return c.String(501, "no WS")
		}
		c.SetWSErrorHandler(func(error) {})
		return c.String(200, "first")
	})
	r.srv.GET("/live", func(c *Context) error {
		if !c.UpgradeWebSocket(func(b []byte) { mu.Lock(); gotB = append(gotB, b...); callsB++; mu.Unlock() }) {
			return c.String(501, "no WS")
		}
		c.SetWSErrorHandler(func(error) {})
		c.SetWSIdleDeadline(time.Now().Add(time.Hour).UnixNano())
		c.SetWSDetachClose(func() {})
		done := c.Detach()
		c.OnRelease(func() { once.Do(func() { close(released) }) })
		go done()
		return nil
	})
	if err := r.feed("GET /stale HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 1: %v", err)
	}
	if set := wsFields1775(r.state); len(set) != 0 {
		t.Fatalf("state left after the stale request: %v", set)
	}
	if err := r.feed("GET /live HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("request 2: %v", err)
	}
	select {
	case <-released:
	case <-time.After(5 * time.Second):
		t.Fatal("the detached Context was not released")
	}
	time.Sleep(100 * time.Millisecond)
	if err := r.feed("\x81\x03abc"); err != nil {
		t.Fatalf("bytes of the live WebSocket: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if callsB != 1 || string(gotB) != "\x81\x03abc" {
		t.Errorf("the second upgrade's callback got %d call(s), %q; want 1, the frame", callsB, gotB)
	}
	if callsA != 0 {
		t.Errorf("the stale callback was called %d time(s), want 0", callsA)
	}
	if set := strings.Join(wsFields1775(r.state), " "); set != "WSDataDelivery OnError OnDetachClose WSReady IdleDeadlineNs" {
		t.Errorf("live WebSocket state: %q", set)
	}
}

// Hijack after UpgradeWebSocket, no Detach: the connection is the caller's.
// ProcessH1 returns ErrHijacked (the engine stops reading the socket and drops
// the connection's H1State), so the delivery function never receives data: the
// caller reads the socket itself. The clear does not run for it (c.hijacked):
// the state is still on the dropped H1State. It passes on main.
func TestHijackAfterUpgradeNeverDelivers1775(t *testing.T) {
	r := newRig1775(t)
	cli, srvSide := net.Pipe()
	defer func() { _ = cli.Close() }()
	defer func() { _ = srvSide.Close() }()
	r.state.HijackFn = func() (net.Conn, error) { return srvSide, nil }
	r.srv.GET("/ws", func(c *Context) error {
		if !r.install(c) {
			return c.String(501, "no WS")
		}
		nc, err := c.Hijack()
		if err != nil {
			return err
		}
		_ = nc
		return nil
	})
	err := r.feed("GET /ws HTTP/1.1\r\nHost: x\r\n\r\n")
	if !errors.Is(err, conn.ErrHijacked) {
		t.Fatalf("ProcessH1 returned %v, want ErrHijacked", err)
	}
	if calls, got := r.snapshot(); calls != 0 {
		t.Errorf("the delivery function was called %d time(s) with %q on a hijacked connection", calls, got)
	}
	if len(r.out) != 0 {
		t.Errorf("an HTTP answer was written on a hijacked connection: %q", r.out)
	}
	if got, want := strings.Join(wsFields1775(r.state), " "), "WSDataDelivery OnError OnDetachClose WSReady IdleDeadlineNs"; got != want {
		t.Errorf("state on a hijacked connection: %q, want %q (not cleared)", got, want)
	}
}

// ---- from upgrade_unchanged_1770_test.go ----

// celeris#1770: a successful UpgradeWebSocket changes nothing but the head a
// StreamWriter sends itself. On main and here: IsWritten stays false until Detach;
// after Detach Blob, NoContent and Respond return ErrDetached; the router's error
// answer still runs the ErrorHandler. Engine-free (public API only: it passes on
// the main tree too).
func TestUpgradeWebSocketChangesNothingElse1770(t *testing.T) {
	rec := &recordingStreamer835{}
	s := newKeptStream(rec)
	s.OnWSUpgrade = func(func([]byte)) {}
	defer s.Release()
	c := acquireContext(s)
	if !c.UpgradeWebSocket(func([]byte) {}) {
		t.Fatal("UpgradeWebSocket refused")
	}
	if c.IsWritten() {
		t.Error("IsWritten is true after UpgradeWebSocket, before Detach (main: false)")
	}
	done := c.Detach()
	if err := c.Blob(200, "text/plain", []byte("x")); !errors.Is(err, ErrDetached) {
		t.Errorf("Blob after upgrade and Detach: %v, want ErrDetached", err)
	}
	if err := c.NoContent(204); !errors.Is(err, ErrDetached) {
		t.Errorf("NoContent after upgrade and Detach: %v, want ErrDetached", err)
	}
	if err := c.Respond(200, "x"); !errors.Is(err, ErrDetached) {
		t.Errorf("Respond after upgrade and Detach: %v, want ErrDetached", err)
	}
	done()
	releaseContext(c)
}

func TestUpgradeThenErrorCallsErrorHandler1770(t *testing.T) {
	var called, detachedAtCall bool // detachedAtCall: c.detached when the ErrorHandler ran
	srv := New(Config{})
	srv.GET("/x", func(c *Context) error {
		if !c.UpgradeWebSocket(func([]byte) {}) {
			return errors.New("refused")
		}
		done := c.Detach()
		defer done()
		return errors.New("error after upgrade")
	})
	adapter := &routerAdapter{server: srv, errorHandler: func(c *Context, err error) {
		called, detachedAtCall = true, c.detached
	}}
	st := stream.NewStream(1)
	defer st.Release()
	st.Headers = [][2]string{{":method", "GET"}, {":path", "/x"}, {":scheme", "http"}, {":authority", "localhost"}}
	st.ResponseWriter = &recordingStreamer835{}
	st.OnWSUpgrade = func(func([]byte)) {}
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatalf("HandleStream: %v", err)
	}
	if !called {
		t.Error("the ErrorHandler was not called for an error returned after a successful upgrade (main: called)")
	}
	if !detachedAtCall {
		t.Error("the ErrorHandler ran on a Context that is not detached (the handler detached before it returned the error)")
	}
}
