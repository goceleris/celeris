package celeris

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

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
