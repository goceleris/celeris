package celeris

import (
	"context"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// markedStream1505 is a handler recorded as a stream handler, as sse.New
// records the one it returns. It sleeps for d.
func markedStream1505(d time.Duration) HandlerFunc {
	h := HandlerFunc(func(c *Context) error {
		time.Sleep(d)
		return c.String(200, "stream")
	})
	ctxkit.MarkStreamHandler(h)
	return h
}

// plain1505 is a handler that is not one.
func plain1505(d time.Duration) HandlerFunc {
	return func(c *Context) error {
		time.Sleep(d)
		return c.String(200, "ok")
	}
}

// h2View1505 is the resolver the HTTP/2 processor takes from the adapter.
func h2View1505(t *testing.T, s *Server) stream.AsyncRouteResolver {
	t.Helper()
	p, ok := any(&routerAdapter{server: s}).(stream.H2RouteResolverProvider)
	if !ok {
		t.Fatal("routerAdapter gives the HTTP/2 processor no resolver of its own")
	}
	return p.H2RouteResolver()
}

func TestStreamRouteIsAsyncForHTTP2Only1505(t *testing.T) {
	s := New(Config{})
	mark, plain := markedStream1505(0), plain1505(0)
	pass := func(c *Context) error { return c.Next() }

	s.GET("/events", mark)
	s.GET("/u/:id/events", mark)
	s.GET("/u/:id", plain)
	s.GET("/files/*rest", mark)
	s.GET("/mixed/fixed", plain)
	s.GET("/mixed/:name", mark)
	s.Group("/g", pass).GET("/events", mark)
	s.Handle("PROPFIND", "/dav", mark)
	s.GET("/behind", pass, mark)
	s.GET("/used", mark).Use(pass)

	s.GET("/before", mark, plain) // the last handler is the route's
	s.GET("/sync", mark).Sync()
	s.Group("/gs").Sync().GET("/events", mark)
	s.GET("/replaced", mark)
	s.GET("/replaced", plain)
	s.GET("/restored", plain)
	s.GET("/restored", mark)
	s.GET("/wrapped", func(c *Context) error { return mark(c) })
	s.GET("/plain", plain)

	h2 := h2View1505(t, s)
	if !h2.HasAsyncRoutes() {
		t.Fatal("HTTP/2 view: HasAsyncRoutes is false with stream routes")
	}
	for _, c := range []struct {
		method, path string
		want         bool
	}{
		{"GET", "/events", true},
		{"HEAD", "/events", true},
		{"POST", "/events", false},
		{"GET", "/events/", false},
		{"GET", "/eventsx", false},
		{"GET", "/u/7/events", true},
		{"GET", "//u/7/events", true},
		{"GET", "/u/7", false},
		{"GET", "/files/a/b", true},
		{"GET", "/mixed/x", true},
		{"GET", "/mixed/fixed", false},
		{"GET", "/g/events", true},
		{"PROPFIND", "/dav", true},
		{"GET", "/behind", true},
		{"GET", "/used", true},
		{"GET", "/before", false},
		{"GET", "/sync", false},
		{"GET", "/gs/events", false},
		{"GET", "/replaced", false},
		{"GET", "/restored", true},
		{"GET", "/wrapped", false},
		{"GET", "/plain", false},
		{"GET", "/nothing", false},
	} {
		if got := h2.RouteAsync(c.method, c.path); got != c.want {
			t.Errorf("HTTP/2 %s %s: async = %t, want %t", c.method, c.path, got, c.want)
		}
	}

	// HTTP/1, the engine configuration and the metrics see none of it.
	h1 := &routerAdapter{server: s}
	for _, path := range []string{"/events", "/u/7/events", "/files/a"} {
		if h1.RouteAsync("GET", path) {
			t.Errorf("HTTP/1 GET %s: async, want the route as it was registered (sync)", path)
		}
	}
	if h1.HasAsyncRoutes() || h1.AsyncRouteCount() != 0 || s.AsyncHandlers() {
		t.Errorf("HasAsyncRoutes %t, AsyncRouteCount %d, AsyncHandlers %t; want false, 0, false",
			h1.HasAsyncRoutes(), h1.AsyncRouteCount(), s.AsyncHandlers())
	}
}

// .Async() on a stream route is the explicit mark, and it stays one.
func TestStreamRouteExplicitAsync1505(t *testing.T) {
	s := New(Config{})
	s.GET("/events", markedStream1505(0)).Async()
	s.GET("/again", markedStream1505(0)).Sync().Async()
	s.Group("/g").Async().GET("/events", markedStream1505(0))
	h1, h2 := &routerAdapter{server: s}, h2View1505(t, s)
	for _, path := range []string{"/events", "/again", "/g/events"} {
		if !h1.RouteAsync("GET", path) || !h2.RouteAsync("GET", path) {
			t.Errorf("GET %s: HTTP/1 %t, HTTP/2 %t; want both async", path, h1.RouteAsync("GET", path), h2.RouteAsync("GET", path))
		}
	}
	if n := h1.AsyncRouteCount(); n != 3 {
		t.Errorf("AsyncRouteCount = %d, want 3", n)
	}
}

// A server with no stream route gives the HTTP/2 processor the adapter itself,
// whatever else it has, and one with a stream route looks nothing up, and
// allocates nothing, for a request whose path does not begin like the stream
// route's.
func TestStreamRouteCostsOtherRoutesNoLookup1505(t *testing.T) {
	sync := New(Config{})
	sync.GET("/users/:id", plain1505(0))
	async := New(Config{})
	async.GET("/users/:id", plain1505(0)).Async()
	async.GET("/x", plain1505(0))
	adaptive := New(Config{AsyncHandlers: true})
	adaptive.GET("/users/:id", plain1505(0))
	unmarked := New(Config{}) // had a stream route, and has none now
	unmarked.GET("/events", markedStream1505(0)).Sync()
	for name, srv := range map[string]*Server{"sync": sync, "async": async, "adaptive": adaptive, "unmarked": unmarked} {
		view := h2View1505(t, srv)
		if a, ok := view.(*routerAdapter); !ok || a.server != srv {
			t.Errorf("%s server with no stream route: the HTTP/2 processor is given a %T, want the *routerAdapter itself", name, view)
		}
	}
	if h2View1505(t, sync).HasAsyncRoutes() {
		t.Error("HasAsyncRoutes is true on a sync server with no stream route: the processor would resolve every stream")
	}

	s := New(Config{})
	s.GET("/events", markedStream1505(0))
	s.GET("/rooms/:room/events", markedStream1505(0))
	s.GET("/users/:id", plain1505(0))
	h2 := h2View1505(t, s)
	for _, path := range []string{"/users/42", "/", "/event"} {
		if n := testing.AllocsPerRun(100, func() {
			if h2.RouteAsync("GET", path) {
				t.Fatalf("GET %s resolved to a stream route", path)
			}
		}); n != 0 {
			t.Errorf("GET %s: %v allocations, want 0", path, n)
		}
	}
}

// With AsyncHandlers, the route is timed on the loop for HTTP/1. An HTTP/2
// stream of it runs on the worker pool for as long as the stream lasts, and
// that length must not promote the route, or its HTTP/1 connections would move
// to a dispatch goroutine. The control is the same run of an unmarked handler.
func TestStreamRouteHTTP2RunDoesNotPromote1505(t *testing.T) {
	const run = 20 * time.Millisecond
	s := New(Config{AsyncHandlers: true})
	s.GET("/events", markedStream1505(run))
	s.GET("/slow", plain1505(run))
	ra := &routerAdapter{server: s}
	ra.buildUnmatchedChains()
	for _, path := range []string{"/events", "/slow"} {
		st, _ := newTestStream("GET", path) // no OnDetach hook: as an HTTP/2 stream
		if err := ra.HandleStream(context.Background(), st); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		st.Release()
	}
	if s.router.isPromoted("/events") {
		t.Error("a long HTTP/2 run of a stream route promoted it")
	}
	if !s.router.isPromoted("/slow") {
		t.Error("control: a run of the same length of a plain route did not promote it")
	}
}
