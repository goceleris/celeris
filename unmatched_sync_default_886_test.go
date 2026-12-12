package celeris

import (
	"bytes"
	"context"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris/internal/conn"
)

// celeris#886: under the sync default with .Async() routes the server
// dispatches async, so a request no route matches must be able to leave the
// event loop too. Its global middleware has no .Async() mark to carry: like
// the unmatched chain of an async-default server, it runs inline until a run
// blocks, then async.

// TestSlowUnmatchedMiddlewareDoesNotStallTheLoop886: on one HTTP/2
// connection, served by the real router adapter through the in-memory engine
// (conn.ProcessH2, whose caller is the event loop), a global middleware that
// blocks on a 404 holds up that one request, not the connection's next one.
// The first such 404 runs inline and is timed; the next one runs on the worker
// pool.
func TestSlowUnmatchedMiddlewareDoesNotStallTheLoop886(t *testing.T) {
	release := make(chan struct{})
	s := New(Config{}) // the sync default
	s.Use(func(c *Context) error {
		switch c.Path() {
		case "/slow-once":
			time.Sleep(20 * time.Millisecond) // over unmatchedImmediateThreshold
		case "/held":
			<-release
		}
		return c.Next()
	})
	s.GET("/ping", func(c *Context) error { return c.String(200, "pong") })
	s.GET("/db", func(c *Context) error { return c.String(200, "db") }).Async()
	ra := &routerAdapter{server: s}
	ra.buildUnmatchedChains()
	l := &lateH2{t: t, ra: ra}
	l.st = conn.NewH2State(ra, conn.H2Config{}, l.write, nil)
	t.Cleanup(func() { conn.CloseH2(l.st) })

	get := func(id uint32, path string) []byte {
		return lateFrames(t, func(fr *http2.Framer, enc *hpack.Encoder, hb *bytes.Buffer) {
			for _, hf := range []hpack.HeaderField{{Name: ":method", Value: "GET"}, {Name: ":scheme", Value: "http"}, {Name: ":authority", Value: "x"}, {Name: ":path", Value: path}} {
				_ = enc.WriteField(hf)
			}
			_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: id, BlockFragment: hb.Bytes(), EndStream: true, EndHeaders: true})
		})
	}
	l.process(append([]byte(http2.ClientPreface), lateFrames(t, func(fr *http2.Framer, _ *hpack.Encoder, _ *bytes.Buffer) {
		_ = fr.WriteSettings()
	})...))
	l.process(get(1, "/slow-once"))
	l.waitPool()

	// The loop: it reads the held 404, then GET /ping behind it.
	loop := make(chan struct{})
	go func() {
		defer close(loop)
		for _, in := range [][]byte{get(3, "/held"), get(5, "/ping")} {
			if err := conn.ProcessH2(context.Background(), in, l.st, ra, l.write, conn.H2Config{}); err != nil {
				t.Error(err)
			}
		}
	}()
	select {
	case <-loop:
	case <-time.After(5 * time.Second):
		t.Error("the event loop is still inside the 404's blocking middleware after 5 s: it ran inline, and GET /ping behind it waits")
		close(release)
		<-loop
		return
	}
	l.drain()
	answered := map[uint32]bool{}
	for _, f := range lateParse(t, l.bytesWritten()) {
		if f.typ == http2.FrameData && f.flags.Has(http2.FlagDataEndStream) {
			answered[f.stream] = true
		}
	}
	if !answered[5] {
		t.Error("GET /ping was not answered while the 404 was held")
	}
	if answered[3] {
		t.Error("the held 404 was answered before its middleware was released")
	}
	close(release)
	l.waitPool()
}

// TestUnmatchedDispatchFollowsAsyncRoutes886 is the dispatch decision at the
// adapter, which the engines ask (RouteAsync): after one blocking run of an
// unmatched request, it is true under the sync default only when a route is
// .Async(), for a 404 and a 405, and the sync routes stay inline.
func TestUnmatchedDispatchFollowsAsyncRoutes886(t *testing.T) {
	for _, tc := range []struct {
		name       string
		asyncRoute bool
		want       bool
	}{
		{"sync-default/async-route", true, true},
		{"sync-default/no-async-route", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{})
			s.Use(func(c *Context) error {
				if c.Path() != "/ping" {
					time.Sleep(20 * time.Millisecond)
				}
				return c.Next()
			})
			s.GET("/ping", func(c *Context) error { return c.String(200, "pong") })
			if tc.asyncRoute {
				s.GET("/db", func(c *Context) error { return c.String(200, "db") }).Async()
			}
			ra := &routerAdapter{server: s}
			ra.buildUnmatchedChains()
			if got := ra.HasAsyncRoutes(); got != tc.asyncRoute {
				t.Errorf("HasAsyncRoutes() = %v, want %v", got, tc.asyncRoute)
			}
			if ra.RouteAsync("GET", "/nope") {
				t.Error("RouteAsync(GET /nope) = true before any run, want false")
			}
			st, _ := newTestStream("GET", "/nope")
			defer st.Release()
			if err := ra.HandleStream(context.Background(), st); err != nil {
				t.Fatal(err)
			}
			for _, rq := range [][2]string{{"GET", "/nope"}, {"DELETE", "/ping"}} {
				if got := ra.RouteAsync(rq[0], rq[1]); got != tc.want {
					t.Errorf("after a blocking run: RouteAsync(%s %s) = %v, want %v", rq[0], rq[1], got, tc.want)
				}
			}
			if ra.RouteAsync("GET", "/ping") {
				t.Error("RouteAsync(GET /ping) = true for a sync route")
			}
		})
	}
}
