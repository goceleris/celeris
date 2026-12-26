package celeris

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// ---- from allow_on_405_answer_889_test.go ----

// celeris#889 (from #852's round-2 review): the 405's Allow header is set by
// the end of the 405 chain, not before the global middleware, so a
// middleware's own answer to a request whose method no route takes (an auth
// 401) does not tell an unauthenticated client which methods the path takes.

func TestAllowOnlyOnThe405Answer889(t *testing.T) {
	auth := func(c *Context) error {
		if c.Header("authorization") == "" {
			return c.Blob(401, "text/plain", []byte("unauthorized"))
		}
		return c.Next()
	}
	for _, custom := range []bool{false, true} {
		name := "builtin"
		if custom {
			name = "custom-handler"
		}
		t.Run(name, func(t *testing.T) {
			s := New(Config{})
			s.Use(auth)
			s.GET("/admin/users", func(c *Context) error { return c.String(200, "ok") })
			s.POST("/admin/users", func(c *Context) error { return c.String(201, "ok") })
			if custom {
				s.MethodNotAllowed(func(c *Context) error { return c.String(405, "custom 405") })
			}

			// Unauthenticated: the middleware answers, with no Allow, on a
			// path with routes and on one without.
			for _, rq := range [][2]string{{"DELETE", "/admin/users"}, {"GET", "/nope"}} {
				for arm, rw := range serve852(t, s, rq[0], rq[1]) {
					desc := arm + " " + rq[0] + " " + rq[1]
					r := one852(t, desc, rw)
					if r.status != 401 {
						t.Errorf("%s: status %d, want 401", desc, r.status)
					}
					if a := r.header("allow"); len(a) != 0 {
						t.Errorf("%s: Allow %v on the middleware's own 401: it names the methods the path takes to an unauthenticated client", desc, a)
					}
				}
			}

			// Admitted: the 405 itself carries the one Allow header listing
			// the methods the path takes, builtin or custom handler alike.
			s2 := New(Config{})
			s2.Use(func(c *Context) error { return c.Next() })
			s2.GET("/admin/users", func(c *Context) error { return c.String(200, "ok") })
			s2.POST("/admin/users", func(c *Context) error { return c.String(201, "ok") })
			if custom {
				s2.MethodNotAllowed(func(c *Context) error { return c.String(405, "custom 405") })
			}
			for arm, rw := range serve852(t, s2, "DELETE", "/admin/users") {
				r := one852(t, arm, rw)
				if r.status != 405 {
					t.Fatalf("%s: status %d, want 405", arm, r.status)
				}
				a := r.header("allow")
				if len(a) != 1 || !strings.Contains(a[0], "GET") || !strings.Contains(a[0], "POST") || strings.Contains(a[0], "DELETE") {
					t.Errorf("%s: Allow %v on the 405, want one header listing GET and POST and not DELETE", arm, a)
				}
			}
		})
	}
}

// TestAllowOnA405WithTheChainStartedByStart889: the chains Start builds
// (buildUnmatchedChains) end in the same Allow-setting step, and the context's
// per-request value does not leak into the next request that reuses it.
func TestAllowOnA405WithTheChainStartedByStart889(t *testing.T) {
	s := New(Config{})
	s.Use(func(c *Context) error {
		if c.Method() == "DELETE" && c.Header("authorization") == "" {
			return c.Blob(401, "text/plain", []byte("unauthorized"))
		}
		return c.Next()
	})
	s.GET("/x", func(c *Context) error { return c.String(200, "ok") })
	ra := &routerAdapter{server: s}
	ra.buildUnmatchedChains()
	run := func(method, path string, hdr ...string) recordedResponse852 {
		t.Helper()
		st, _ := newTestStream(method, path)
		for i := 0; i+1 < len(hdr); i += 2 {
			st.Headers = append(st.Headers, [2]string{hdr[i], hdr[i+1]})
		}
		rw := &recordingRW852{}
		st.ResponseWriter = rw
		if err := ra.HandleStream(t.Context(), st); err != nil {
			t.Fatal(err)
		}
		st.Release()
		return one852(t, method+" "+path, rw)
	}
	if r := run("DELETE", "/x"); r.status != 401 || len(r.header("allow")) != 0 {
		t.Errorf("unauthenticated DELETE /x: %d allow=%v, want 401 and no Allow", r.status, r.header("allow"))
	}
	if r := run("POST", "/x"); r.status != 405 || len(r.header("allow")) != 1 {
		t.Errorf("POST /x: %d allow=%v, want 405 with one Allow", r.status, r.header("allow"))
	}
	if r := run("GET", "/nope"); r.status != 404 || len(r.header("allow")) != 0 {
		t.Errorf("GET /nope: %d allow=%v, want 404 and no Allow", r.status, r.header("allow"))
	}
}

// ---- from auto_head_options_421_test.go ----

// Tests for celeris#421: a HEAD request to a path that has a GET route and no
// HEAD route is answered by the GET route (the engine drops the body; RFC 9110
// §9.3.2), and an OPTIONS request to a path that has any route and no OPTIONS
// route is answered 200 with an Allow header listing every method the path
// answers, Content-Length: 0 (§9.3.7, §10.2.1). Explicit HEAD and OPTIONS
// routes still win, a method the path does not answer still gets 405, and its
// Allow header now lists HEAD and OPTIONS too.

type resp421 struct {
	status  int
	headers [][2]string
	body    string
}

func (r resp421) header(k string) string {
	for _, h := range r.headers {
		if h[0] == k {
			return h[1]
		}
	}
	return ""
}

func (r resp421) headerCount(k string) int {
	n := 0
	for _, h := range r.headers {
		if h[0] == k {
			n++
		}
	}
	return n
}

func serve421(t *testing.T, s *Server, method, path string, hdrs ...[2]string) resp421 {
	t.Helper()
	st, rw := newTestStream(method, path)
	st.Headers = append(st.Headers, hdrs...)
	// A bare adapter, as the other router tests use; the chains doPrepare
	// builds are exercised on real engines in
	// TestAutoHeadOptionsOnEveryEngine421.
	if err := (&routerAdapter{server: s}).HandleStream(context.Background(), st); err != nil {
		t.Fatal(err)
	}
	st.Release()
	return resp421{rw.status, rw.headers, string(rw.body)}
}

func newServer421() *Server {
	s := New(Config{})
	s.GET("/r", func(c *Context) error {
		c.SetHeader("x-method-seen", c.Method())
		return c.String(200, "hello")
	})
	s.POST("/r", func(c *Context) error { return c.String(201, "made") })
	s.GET("/u/:id", func(c *Context) error { return c.String(200, "user %s", c.Param("id")) })
	s.GET("/files/*path", func(c *Context) error { return c.String(200, "file %s", c.Param("path")) })
	s.POST("/only-post", func(c *Context) error { return c.String(200, "posted") })
	s.GET("/x", func(c *Context) error { return c.String(200, "get-x") })
	s.HEAD("/x", func(c *Context) error {
		c.SetHeader("x-explicit-head", "1")
		return c.NoContent(204)
	})
	s.OPTIONS("/o", func(c *Context) error {
		c.SetHeader("x-explicit-options", "1")
		return c.NoContent(204)
	})
	s.GET("/o", func(c *Context) error { return c.String(200, "get-o") })
	s.Handle("PROPFIND", "/dav", func(c *Context) error { return c.String(207, "multi") })
	s.GET("/dav", func(c *Context) error { return c.String(200, "dav") })
	g := s.Group("/api", func(c *Context) error {
		c.SetHeader("x-group-mw", "1")
		return c.Next()
	})
	g.GET("/v", func(c *Context) error { return c.String(200, "v1") })
	s.GET("/async", func(c *Context) error { return c.String(200, "a") }).Async()
	return s
}

func TestAutoHead421(t *testing.T) {
	s := newServer421()
	cases := []struct {
		name, path string
		status     int
		body       string
		check      func(t *testing.T, r resp421)
	}{
		{"static-route", "/r", 200, "hello", func(t *testing.T, r resp421) {
			if got := r.header("x-method-seen"); got != "HEAD" {
				t.Fatalf("the GET handler saw method %q, want HEAD", got)
			}
			if got := r.header("content-length"); got != "5" {
				t.Fatalf("content-length %q, want the GET body's 5", got)
			}
		}},
		{"param-route", "/u/42", 200, "user 42", nil},
		{"catch-all-route", "/files/a/b.txt", 200, "file /a/b.txt", nil},
		{"group-route-runs-group-middleware", "/api/v", 200, "v1", func(t *testing.T, r resp421) {
			if r.header("x-group-mw") != "1" {
				t.Fatal("group middleware did not run for HEAD")
			}
		}},
		{"explicit-head-wins", "/x", 204, "", func(t *testing.T, r resp421) {
			if r.header("x-explicit-head") != "1" {
				t.Fatal("explicit HEAD handler did not run")
			}
		}},
		{"post-only-is-405", "/only-post", 405, "405 Method Not Allowed", func(t *testing.T, r resp421) {
			if got := r.header("allow"); got != "POST, OPTIONS" {
				t.Fatalf("allow %q, want %q", got, "POST, OPTIONS")
			}
		}},
		{"unknown-path-is-404", "/nope", 404, "404 Not Found", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := serve421(t, s, "HEAD", tc.path)
			// The mock writer records the body the handler produced; the
			// engines drop it for HEAD (TestAutoHeadOptionsOnEveryEngine421).
			if r.status != tc.status || r.body != tc.body {
				t.Fatalf("HEAD %s: %d %q, want %d %q", tc.path, r.status, r.body, tc.status, tc.body)
			}
			if tc.check != nil {
				tc.check(t, r)
			}
		})
	}
	t.Run("async-flag-follows-the-get-route", func(t *testing.T) {
		if !s.router.routeAsync("GET", "/async") {
			t.Fatal("fixture: GET /async is not async")
		}
		if !s.router.routeAsync("HEAD", "/async") {
			t.Fatal("HEAD /async resolves to a sync dispatch; the GET route it runs is async")
		}
		if s.router.routeAsync("HEAD", "/r") {
			t.Fatal("HEAD /r resolves to async; GET /r is sync")
		}
	})
}

func TestAutoOptions421(t *testing.T) {
	s := newServer421()
	cases := []struct {
		name, path string
		status     int
		allow      string
		check      func(t *testing.T, r resp421)
	}{
		{"get-and-post", "/r", 200, "GET, POST, HEAD, OPTIONS", nil},
		{"param-route", "/u/7", 200, "GET, HEAD, OPTIONS", nil},
		{"post-only", "/only-post", 200, "POST, OPTIONS", nil},
		{"explicit-head-listed-once", "/x", 200, "GET, HEAD, OPTIONS", nil},
		{"custom-method", "/dav", 200, "GET, HEAD, OPTIONS, PROPFIND", nil},
		{"explicit-options-wins", "/o", 204, "", func(t *testing.T, r resp421) {
			if r.header("x-explicit-options") != "1" {
				t.Fatal("explicit OPTIONS handler did not run")
			}
		}},
		{"unknown-path-is-404", "/nope", 404, "", nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := serve421(t, s, "OPTIONS", tc.path)
			if r.status != tc.status || r.header("allow") != tc.allow {
				t.Fatalf("OPTIONS %s: %d allow %q, want %d allow %q", tc.path, r.status, r.header("allow"), tc.status, tc.allow)
			}
			if tc.status == 200 {
				if r.body != "" || r.header("content-length") != "0" || r.headerCount("content-length") != 1 {
					t.Fatalf("OPTIONS %s: body %q content-length %q (x%d), want empty and exactly one \"0\"",
						tc.path, r.body, r.header("content-length"), r.headerCount("content-length"))
				}
				if r.headerCount("allow") != 1 {
					t.Fatalf("OPTIONS %s: %d allow headers", tc.path, r.headerCount("allow"))
				}
			}
			if tc.check != nil {
				tc.check(t, r)
			}
		})
	}
}

func TestAutoOptionsRunsGlobalMiddleware421(t *testing.T) {
	s := New(Config{})
	s.Use(func(c *Context) error {
		c.SetHeader("x-global", "1")
		// A preflight-style middleware answers OPTIONS itself.
		if c.Method() == "OPTIONS" && c.Header("access-control-request-method") != "" {
			c.SetHeader("access-control-allow-methods", "GET")
			return c.NoContent(204)
		}
		return c.Next()
	})
	s.GET("/r", func(c *Context) error { return c.String(200, "hello") })

	r := serve421(t, s, "OPTIONS", "/r")
	if r.status != 200 || r.header("x-global") != "1" || r.header("allow") != "GET, HEAD, OPTIONS" {
		t.Fatalf("plain OPTIONS: %d x-global %q allow %q", r.status, r.header("x-global"), r.header("allow"))
	}
	r = serve421(t, s, "OPTIONS", "/r", [2]string{"origin", "https://a.example"}, [2]string{"access-control-request-method", "GET"})
	if r.status != 204 || r.header("access-control-allow-methods") != "GET" {
		t.Fatalf("preflight: %d access-control-allow-methods %q, want the middleware's 204", r.status, r.header("access-control-allow-methods"))
	}
}

func TestMethodNotAllowed421(t *testing.T) {
	s := newServer421()
	r := serve421(t, s, "DELETE", "/r")
	if r.status != 405 || r.header("allow") != "GET, POST, HEAD, OPTIONS" {
		t.Fatalf("DELETE /r: %d allow %q, want 405 %q", r.status, r.header("allow"), "GET, POST, HEAD, OPTIONS")
	}
	r = serve421(t, s, "PUT", "/x")
	if r.status != 405 || r.header("allow") != "GET, HEAD, OPTIONS" {
		t.Fatalf("PUT /x: %d allow %q", r.status, r.header("allow"))
	}

	// A custom 405 handler still answers what the path does not answer,
	// and no longer sees HEAD (GET route) or OPTIONS.
	s2 := New(Config{})
	s2.GET("/r", func(c *Context) error { return c.String(200, "hello") })
	s2.MethodNotAllowed(func(c *Context) error { return c.String(405, "custom") })
	if r := serve421(t, s2, "DELETE", "/r"); r.status != 405 || r.body != "custom" || r.header("allow") != "GET, HEAD, OPTIONS" {
		t.Fatalf("custom 405: %d %q allow %q", r.status, r.body, r.header("allow"))
	}
	if r := serve421(t, s2, "HEAD", "/r"); r.status != 200 {
		t.Fatalf("HEAD with a custom 405 handler: %d", r.status)
	}
	if r := serve421(t, s2, "OPTIONS", "/r"); r.status != 200 || r.header("allow") != "GET, HEAD, OPTIONS" {
		t.Fatalf("OPTIONS with a custom 405 handler: %d allow %q", r.status, r.header("allow"))
	}
}

// ---- from auto_head_options_switch_891_test.go ----

// Tests for celeris#891 item 26: Config.DisableAutoHEAD and
// Config.DisableAutoOPTIONS switch the automatic answers of celeris#421 off.
// The zero value keeps them on (auto_head_options_421_test.go); with a switch
// set, the request is answered like a method the path does not support, and
// the Allow header lists only what the path answers.

func newServer891(cfg Config) *Server {
	s := New(cfg)
	s.GET("/r", func(c *Context) error {
		c.SetHeader("x-method-seen", c.Method())
		return c.String(200, "hello")
	})
	s.POST("/r", func(c *Context) error { return c.String(201, "made") })
	s.GET("/u/:id", func(c *Context) error { return c.String(200, "user %s", c.Param("id")) })
	s.GET("/x", func(c *Context) error { return c.String(200, "get-x") })
	s.HEAD("/x", func(c *Context) error {
		c.SetHeader("x-explicit-head", "1")
		return c.NoContent(204)
	})
	s.GET("/o", func(c *Context) error { return c.String(200, "get-o") })
	s.OPTIONS("/o", func(c *Context) error {
		c.SetHeader("x-explicit-options", "1")
		return c.NoContent(204)
	})
	s.GET("/async", func(c *Context) error { return c.String(200, "a") }).Async()
	return s
}

func TestDisableAutoHEAD891(t *testing.T) {
	s := newServer891(Config{DisableAutoHEAD: true})
	cases := []struct {
		method, path string
		status       int
		allow        string
	}{
		{"HEAD", "/r", 405, "GET, POST, OPTIONS"},
		{"HEAD", "/u/42", 405, "GET, OPTIONS"},
		{"HEAD", "/x", 204, ""}, // an explicit HEAD route still answers
		{"HEAD", "/nope", 404, ""},
		{"OPTIONS", "/r", 200, "GET, POST, OPTIONS"}, // HEAD is not listed, OPTIONS still is
		{"OPTIONS", "/x", 200, "GET, HEAD, OPTIONS"}, // listed where a HEAD route exists
		{"DELETE", "/r", 405, "GET, POST, OPTIONS"},
		{"GET", "/r", 200, ""},
	}
	for _, tc := range cases {
		r := serve421(t, s, tc.method, tc.path)
		if r.status != tc.status || r.header("allow") != tc.allow {
			t.Errorf("%s %s: %d allow %q, want %d allow %q", tc.method, tc.path, r.status, r.header("allow"), tc.status, tc.allow)
		}
	}
	if r := serve421(t, s, "HEAD", "/r"); r.header("x-method-seen") != "" {
		t.Error("the GET handler ran for a HEAD request")
	}
	// routeAsync must agree with HandleStream: the HEAD does not resolve to
	// the async GET route it no longer runs.
	if s.router.routeAsync("HEAD", "/async") {
		t.Error("HEAD /async resolves to the async GET route although DisableAutoHEAD is set")
	}
	if !s.router.routeAsync("GET", "/async") {
		t.Error("fixture: GET /async is not async")
	}
}

func TestDisableAutoOPTIONS891(t *testing.T) {
	s := newServer891(Config{DisableAutoOPTIONS: true})
	cases := []struct {
		method, path string
		status       int
		allow        string
	}{
		{"OPTIONS", "/r", 405, "GET, POST, HEAD"},
		{"OPTIONS", "/u/42", 405, "GET, HEAD"},
		{"OPTIONS", "/o", 204, ""}, // an explicit OPTIONS route still answers
		{"OPTIONS", "/nope", 404, ""},
		{"HEAD", "/r", 200, ""}, // auto-HEAD is a separate switch
		{"DELETE", "/r", 405, "GET, POST, HEAD"},
		{"DELETE", "/o", 405, "GET, HEAD, OPTIONS"}, // listed where an OPTIONS route exists
	}
	for _, tc := range cases {
		r := serve421(t, s, tc.method, tc.path)
		if r.status != tc.status || r.header("allow") != tc.allow {
			t.Errorf("%s %s: %d allow %q, want %d allow %q", tc.method, tc.path, r.status, r.header("allow"), tc.status, tc.allow)
		}
	}
}

func TestDisableBothAutoAnswers891(t *testing.T) {
	s := newServer891(Config{DisableAutoHEAD: true, DisableAutoOPTIONS: true})
	for _, tc := range []struct {
		method, path string
		status       int
		allow        string
	}{
		{"HEAD", "/r", 405, "GET, POST"},
		{"OPTIONS", "/r", 405, "GET, POST"},
		{"DELETE", "/r", 405, "GET, POST"},
		{"HEAD", "/x", 204, ""},
		{"OPTIONS", "/o", 204, ""},
		{"OPTIONS", "/nope", 404, ""},
	} {
		r := serve421(t, s, tc.method, tc.path)
		if r.status != tc.status || r.header("allow") != tc.allow {
			t.Errorf("%s %s: %d allow %q, want %d allow %q", tc.method, tc.path, r.status, r.header("allow"), tc.status, tc.allow)
		}
	}
}

// With DisableAutoOPTIONS the OPTIONS request takes the 405 path, which runs
// the same global middleware as the automatic answer did, so a CORS preflight
// installed with Server.Use is still answered, and a custom MethodNotAllowed
// handler is the one that answers a plain OPTIONS.
func TestDisableAutoOPTIONSKeepsGlobalMiddlewareAndPreflight891(t *testing.T) {
	s := New(Config{DisableAutoOPTIONS: true})
	s.Use(func(c *Context) error {
		c.SetHeader("x-global", "1")
		if c.Method() == "OPTIONS" && c.Header("access-control-request-method") != "" {
			c.SetHeader("access-control-allow-methods", "GET")
			return c.NoContent(204)
		}
		return c.Next()
	})
	s.GET("/r", func(c *Context) error { return c.String(200, "hello") })
	s.MethodNotAllowed(func(c *Context) error { return c.String(405, "custom") })

	r := serve421(t, s, "OPTIONS", "/r", [2]string{"origin", "https://a.example"}, [2]string{"access-control-request-method", "GET"})
	if r.status != 204 || r.header("access-control-allow-methods") != "GET" || r.header("x-global") != "1" {
		t.Fatalf("preflight: %d access-control-allow-methods %q x-global %q, want the middleware's 204", r.status, r.header("access-control-allow-methods"), r.header("x-global"))
	}
	r = serve421(t, s, "OPTIONS", "/r")
	if r.status != 405 || r.body != "custom" || r.header("allow") != "GET, HEAD" || r.header("x-global") != "1" {
		t.Fatalf("plain OPTIONS: %d %q allow %q x-global %q, want the custom 405 with Allow GET, HEAD", r.status, r.body, r.header("allow"), r.header("x-global"))
	}
}

// The default is unchanged: a zero Config keeps both automatic answers.
func TestAutoHeadOptionsDefaultOn891(t *testing.T) {
	s := newServer891(Config{})
	if r := serve421(t, s, "HEAD", "/r"); r.status != 200 {
		t.Errorf("HEAD /r with the zero Config: %d, want the GET route's 200", r.status)
	}
	if r := serve421(t, s, "OPTIONS", "/r"); r.status != 200 || r.header("allow") != "GET, POST, HEAD, OPTIONS" {
		t.Errorf("OPTIONS /r with the zero Config: %d allow %q", r.status, r.header("allow"))
	}
}

// ---- from options_allow_rfc9110_889_test.go ----

// celeris#889 (NEW-1 of the umbrella triage): the Allow header of an OPTIONS
// request the router answers is set before the global middleware runs, so a
// middleware's own answer to such a request (an authentication 401, a CORS
// preflight's 204) carries the method list of a routed path too. This is
// intended, and the tests pin it with the RFC reading that makes it so:
//
//   - RFC 9110 §10.2.1: an origin server MUST generate Allow in a 405 and MAY
//     do so in any other response. Allow on a 401, a 204 or a 200 contradicts
//     nothing; and §9.3.7 has the server send Allow in its success answer to
//     OPTIONS, which is the answer a middleware that lets the request through
//     (or a preflight handler that answers it) stands in for.
//   - The 405 is the other way round (celeris#889, allow_on_405_answer_889_test.go):
//     its Allow is set at the end of the chain, since a 405 is a statement
//     about the method and a 401 to an unauthenticated DELETE must not
//     list what the path takes. An OPTIONS request asks exactly that question.
//
// An application that must not name a path's methods to an unauthenticated
// client sets Config.DisableAutoOPTIONS and answers OPTIONS in its own
// middleware or routes.
func TestAllowOnTheMiddlewaresOwnAnswerToOPTIONS889(t *testing.T) {
	const want = "GET, POST, HEAD, OPTIONS"
	newServer := func(disable bool) *Server {
		s := New(Config{DisableAutoOPTIONS: disable})
		s.Use(func(c *Context) error {
			if c.Header("authorization") == "" {
				return c.Blob(401, "text/plain", []byte("unauthorized"))
			}
			if c.Method() == "OPTIONS" && c.Header("access-control-request-method") != "" {
				return c.NoContent(204)
			}
			return c.Next()
		})
		s.GET("/admin/users", func(c *Context) error { return c.String(200, "ok") })
		s.POST("/admin/users", func(c *Context) error { return c.String(201, "ok") })
		return s
	}

	t.Run("401-carries-the-routed-path-Allow", func(t *testing.T) {
		r := serve421(t, newServer(false), "OPTIONS", "/admin/users")
		if r.status != 401 || r.header("allow") != want || r.headerCount("allow") != 1 {
			t.Fatalf("unauthenticated OPTIONS: %d, allow %q (x%d), want 401 with one Allow %q",
				r.status, r.header("allow"), r.headerCount("allow"), want)
		}
	})
	t.Run("preflight-204-carries-it", func(t *testing.T) {
		r := serve421(t, newServer(false), "OPTIONS", "/admin/users",
			[2]string{"authorization", "x"}, [2]string{"access-control-request-method", "GET"})
		if r.status != 204 || r.header("allow") != want {
			t.Fatalf("preflight: %d, allow %q, want 204 with Allow %q", r.status, r.header("allow"), want)
		}
	})
	t.Run("a-path-with-no-route-has-no-Allow", func(t *testing.T) {
		r := serve421(t, newServer(false), "OPTIONS", "/nope")
		if r.status != 401 || r.header("allow") != "" {
			t.Fatalf("OPTIONS on an unrouted path: %d, allow %q, want 401 and none", r.status, r.header("allow"))
		}
	})
	t.Run("DisableAutoOPTIONS-leaves-it-to-the-application", func(t *testing.T) {
		r := serve421(t, newServer(true), "OPTIONS", "/admin/users")
		if r.status != 401 || r.header("allow") != "" {
			t.Fatalf("with DisableAutoOPTIONS: %d, allow %q, want 401 and no Allow", r.status, r.header("allow"))
		}
	})
	t.Run("405-still-sets-Allow-at-the-end-of-the-chain", func(t *testing.T) {
		r := serve421(t, newServer(false), "DELETE", "/admin/users")
		if r.status != 401 || r.header("allow") != "" {
			t.Fatalf("unauthenticated DELETE: %d, allow %q, want the middleware's 401 and no Allow", r.status, r.header("allow"))
		}
		r = serve421(t, newServer(false), "DELETE", "/admin/users", [2]string{"authorization", "x"})
		if r.status != 405 || r.header("allow") != want {
			t.Fatalf("authenticated DELETE: %d, allow %q, want 405 with Allow %q", r.status, r.header("allow"), want)
		}
	})
}

// ---- from unmatched_budget_886_test.go ----

// celeris#886, option A2: the unmatched key is also promoted by a per-loop
// budget of slow-run time: 10 ms of runs over 300 us on ONE loop within 100
// ms. The streak (8 consecutive slow runs) is one count for the key, shared by
// every loop and reset by any fast run on any loop, so a chain that blocks on
// SOME unmatched requests only (an auth or session lookup done when a cookie is
// present) never reached it. These tests are written against HandleStream and
// the existing symbols only, with the window and the budget written out in the
// comments (100 ms, 10 ms), so the same file compiles and runs against r6's
// handler.go and A's and says what each does with the intermittent blocker.
//
// CI step: the Root module race-tests step of ci.yml (line 310; the Unit
// job's root step, which runs every root test not listed in
// .github/root-test-shards.txt: each test here runs well under the 3 s of that
// list). No engine starts, so no memlock is
// needed and nothing skips.
//
// The window is read from the router's promotion clock (nowNano), stubbed here
// (stubNowNano) and stepped by the test, so a "hit every 20 ms" or "one hit a
// second" costs no waiting. The run length is the chain's own sleep, as in the
// other 886 tests: a sleep is a lower bound, so every "promotes" assertion
// holds on any runner; the "does not promote" ones need a run to stay near its
// sleep, so a sleep that came near 10 ms throws the attempt away (repeat886).
// None of these tests skips. They do not run in parallel (the stub does not
// nest).

const budgetBase886 = int64(1_000_000_000_000)

// budgetRig886 is a holdRig886 with the stubbed clock and a way to serve a
// request on a given loop (worker id); loop -1 is a stream with no worker id.
type budgetRig886 struct {
	*holdRig886
	step func(d time.Duration)
}

func (g *budgetRig886) serveOn(t *testing.T, loop int, path string) {
	t.Helper()
	st, _ := newTestStream("GET", path)
	if loop >= 0 {
		st.WorkerID = int32(loop)
		st.WorkerIDSet = true
	}
	if err := g.ra.HandleStream(context.Background(), st); err != nil {
		t.Fatalf("GET %s on loop %d: %v", path, loop, err)
	}
	st.Release()
}

func (g *budgetRig886) promoted() bool { return g.rt.isPromoted(unmatchedAdaptiveKey) }

// withBudgetRig886 is repeat886 with the clock stubbed (one stub for the test)
// and reset to the same instant on every fresh server.
func withBudgetRig886(t *testing.T, attempt func(g *budgetRig886) string) {
	t.Helper()
	clock := stubNowNano(t)
	repeat886(t, func(h *holdRig886) string {
		clock.Store(budgetBase886)
		return attempt(&budgetRig886{holdRig886: h, step: func(d time.Duration) { clock.Add(int64(d)) }})
	})
}

// TestUnmatchedHiccupsDoNotPromote886 (T5): the false promotions the diagnostic
// found, one run of 2.0 to 4.1 ms every 6 to 26 s on one loop, with fast runs
// around it on this loop and another, never promote: one hiccup adds 3 or 4 ms
// to a 10 ms budget; hiccups 6 s apart are 60 windows apart; and a 3 ms run on
// one loop and a 4 ms run on another are two loops' sums, not one. On r6 the
// first run promoted (over 2 ms); A does not promote either.
func TestUnmatchedHiccupsDoNotPromote886(t *testing.T) {
	for _, hold := range []string{"3ms", "4ms"} {
		t.Run(hold, func(t *testing.T) {
			withBudgetRig886(t, func(g *budgetRig886) string {
				for range 4 {
					g.serveOn(t, 1, "/nope")
					g.serveOn(t, 2, "/nope")
				}
				g.serveOn(t, 1, holdPrefix886+hold)
				if g.promoted() {
					return "one " + hold + " unmatched run promoted the key"
				}
				if g.rt.routeAsync("GET", "/nope") {
					return "routeAsync(GET /nope) = true after one " + hold + " run"
				}
				for range 4 {
					g.serveOn(t, 1, "/nope")
					g.serveOn(t, 2, "/nope")
				}
				// The same hiccup on the other loop, within the same 100 ms: two
				// loops, two sums.
				g.step(30 * time.Millisecond)
				g.serveOn(t, 2, holdPrefix886+hold)
				if g.promoted() {
					return "a " + hold + " run on loop 2 added to loop 1's: the budget is per loop"
				}
				// One hiccup every 6 s, on loop 1, for a minute.
				for range 10 {
					g.step(6 * time.Second)
					g.serveOn(t, 1, "/nope")
					g.serveOn(t, 1, holdPrefix886+hold)
					g.serveOn(t, 1, "/nope")
					if g.promoted() {
						return "hiccups of " + hold + " 6 s apart promoted the key"
					}
				}
				return ""
			})
		})
	}
}

// TestUnmatchedBlockerOnEveryRunPromotesOnTheSecond886 (T6): a chain that blocks
// 5 ms on every run, on one loop with no fast run between, has a sum of 5 ms
// after the first run and at least 10 ms after the second, which is the budget
// (a sleep lasts at least its duration, and a sum of exactly 10 ms promotes):
// promoted on the second run, not the first. On r6 the first run promotes (over
// 2 ms), on A the eighth (the streak): the first or the second assertion fails
// there.
func TestUnmatchedBlockerOnEveryRunPromotesOnTheSecond886(t *testing.T) {
	withBudgetRig886(t, func(g *budgetRig886) string {
		g.serveOn(t, 1, holdPrefix886+"5ms")
		if g.promoted() {
			return "promoted by the first 5 ms run"
		}
		g.serveOn(t, 1, holdPrefix886+"5ms")
		if !g.promoted() {
			return "not promoted by the second 5 ms run, a sum of at least 10 ms on the loop"
		}
		if !g.rt.routeAsync("GET", "/nope") {
			return "routeAsync(GET /nope) = false after the budget promoted the key"
		}
		return ""
	})
}

// TestUnmatchedIntermittentBlockerPromotes886 (T7), the reader's probe: a
// chain that blocks only on some unmatched requests, with fast unmatched runs
// between them on the same loop and on another loop. On r6 and A it is never
// promoted by the streak (a fast run resets it, on any loop), so it holds its
// loop on every hit for good.
//
// 5 ms at 50 hits a second on loop 1: the first hit is a sum of 5 ms (not
// promoted), the second, 20 ms later, makes 10 ms: promoted, well within 100
// ms. On r6 the FIRST hit promotes (over 2 ms), so the first assertion fails;
// on A the key is never promoted, so the second fails. 1 ms every 5 ms (200
// hits a second, inside the 0.3 to 2 ms hole r6 and A share): never promoted
// on r6 and A, promoted by the 10th hit at the latest on this one (a sum of at
// least 10 ms, all within 45 ms of the first: a sleep only overshoots). On r6
// that sub-case fails only while each 1 ms sleep stays under 2 ms (a sleep
// that overshoots past 2 ms promotes r6 at once, and the first attempt that
// does passes): likely, not guaranteed. The 5 ms sub-case fails on r6
// deterministically.
func TestUnmatchedIntermittentBlockerPromotes886(t *testing.T) {
	t.Run("5ms/50-per-second", func(t *testing.T) {
		withBudgetRig886(t, func(g *budgetRig886) string {
			for hit := 1; hit <= 6; hit++ {
				g.serveOn(t, 1, holdPrefix886+"5ms")
				g.serveOn(t, 1, "/nope")
				g.serveOn(t, 2, "/nope")
				switch {
				case hit == 1 && g.promoted():
					return "promoted by the first 5 ms hit (a sum of 5 ms)"
				case hit == 2 && !g.promoted():
					return "not promoted by the second 5 ms hit, 20 ms after the first"
				}
				if g.promoted() {
					return ""
				}
				g.step(20 * time.Millisecond)
			}
			return "an intermittent 5 ms blocker at 50 hits a second was not promoted within 100 ms"
		})
	})
	t.Run("1ms/200-per-second", func(t *testing.T) {
		withBudgetRig886(t, func(g *budgetRig886) string {
			for hit := 1; hit <= 20; hit++ {
				g.serveOn(t, 1, holdPrefix886+"1ms")
				g.serveOn(t, 1, "/nope")
				g.serveOn(t, 2, "/nope")
				if g.promoted() {
					return ""
				}
				g.step(5 * time.Millisecond)
			}
			return "an intermittent 1 ms blocker at 200 hits a second was not promoted within 100 ms"
		})
	})
}

// TestUnmatchedRareBlockerDoesNotPromote886 (T8): a blocker that hits once a
// second (5 ms: 0.5 % of a loop), or once in 150 ms (3 %), is NOT promoted. This
// is SOFT and stated: the budget is 10 % of a loop in 100 ms (an aligned window
// of 100 ms holding 10 ms of it), so a blocker below that share, whose hits
// never share a window, holds its loop for 5 ms at each hit and stays inline.
// r6 promoted it at its first hit (over 2 ms) for 5 s; A and this do not.
func TestUnmatchedRareBlockerDoesNotPromote886(t *testing.T) {
	for _, gap := range []time.Duration{time.Second, 150 * time.Millisecond} {
		t.Run(gap.String(), func(t *testing.T) {
			withBudgetRig886(t, func(g *budgetRig886) string {
				for hit := 1; hit <= 30; hit++ {
					g.serveOn(t, 1, "/nope")
					g.serveOn(t, 1, holdPrefix886+"5ms")
					g.serveOn(t, 2, "/nope")
					if g.promoted() {
						return fmt.Sprintf("promoted by hit %d of a 5 ms blocker that hits every %v", hit, gap)
					}
					g.step(gap)
				}
				return ""
			})
		})
	}
}

// TestUnmatchedBudgetIsPerLoop886 (T9): the slots of two loops do not touch.
// A 5 ms run on loop 1 is not undone by any number of fast runs on loop 2 (the
// second 5 ms run on loop 1 makes 10 ms and promotes); a 5 ms run on loop 1
// and one on loop 2 are 5 ms each, not 10 ms (the loops' sums are not added);
// and a run with no worker id has a slot of its own. r6 promoted at the first
// 5 ms run, A never did.
func TestUnmatchedBudgetIsPerLoop886(t *testing.T) {
	t.Run("a fast run on another loop does not reset it", func(t *testing.T) {
		withBudgetRig886(t, func(g *budgetRig886) string {
			g.serveOn(t, 1, holdPrefix886+"5ms")
			if g.promoted() {
				return "promoted by the first 5 ms run"
			}
			for range 50 {
				g.serveOn(t, 2, "/nope")
				g.serveOn(t, 3, "/nope")
			}
			g.step(40 * time.Millisecond)
			g.serveOn(t, 1, holdPrefix886+"5ms")
			if !g.promoted() {
				return "fast runs on loops 2 and 3 reset loop 1's sum"
			}
			return ""
		})
	})
	t.Run("two loops do not add", func(t *testing.T) {
		withBudgetRig886(t, func(g *budgetRig886) string {
			for loop := 1; loop <= 4; loop++ {
				g.serveOn(t, loop, holdPrefix886+"5ms")
				g.step(time.Millisecond)
			}
			if g.promoted() {
				return "one 5 ms run on each of four loops (5 ms each, 20 ms in all) promoted the key"
			}
			return ""
		})
	})
	t.Run("a run with no worker id has a slot", func(t *testing.T) {
		withBudgetRig886(t, func(g *budgetRig886) string {
			g.serveOn(t, -1, holdPrefix886+"5ms")
			if g.promoted() {
				return "promoted by the first 5 ms run"
			}
			g.serveOn(t, 1, "/nope")
			g.step(20 * time.Millisecond)
			g.serveOn(t, -1, holdPrefix886+"5ms")
			if !g.promoted() {
				return "two 5 ms runs of streams with no worker id did not promote"
			}
			return ""
		})
	})
}

// TestUnmatchedSingleRunBarsHold886 (T10): the single-run bar of the unmatched
// key is still 10 ms (one 12 ms run promotes on its own, with a worker id as
// without) and a ROUTE's key still promotes on one run over 2 ms and is not
// touched by the budget (an intermittent 0.7 ms route run is not promoted).
func TestUnmatchedSingleRunBarsHold886(t *testing.T) {
	t.Run("12ms unmatched run", func(t *testing.T) {
		// Not through repeat886: its stall guard throws away a run of 12 ms by
		// design. A sleep lasts at least 12 ms, so this holds on any runner.
		clock := stubNowNano(t)
		clock.Store(budgetBase886)
		g := &budgetRig886{holdRig886: newHoldRig886(t)}
		g.serveOn(t, 1, holdPrefix886+"12ms")
		if !g.promoted() {
			t.Error("one 12 ms unmatched run did not promote the key")
		}
	})
	t.Run("3ms route run", func(t *testing.T) {
		withBudgetRig886(t, func(g *budgetRig886) string {
			g.routeHold.Store(int64(3 * time.Millisecond))
			g.serveOn(t, 1, "/r")
			if !g.rt.isPromoted("/r") {
				return "one 3 ms run of the route did not promote it"
			}
			if g.promoted() {
				return "a run of a route promoted the unmatched key"
			}
			return ""
		})
	})
	t.Run("intermittent 0.7ms route", func(t *testing.T) {
		// The hold is over adaptivePromoteThreshold (300 us), so every slow run
		// would feed a budget that counted a route's runs: 20 of them within
		// 60 ms of the stubbed clock sum to 14 ms, over the 10 ms budget. It is
		// well under the route's 2 ms bar, 1.3 ms below it.
		//
		// The stub clock cannot time these runs: handler.go measures a run with
		// time.Now and time.Since, not with nowNano, which only the windows and
		// the promotion stamps read. So a stall of the runner stretches a hold
		// (a loaded runner stretched one past 2 ms in every attempt of six,
		// which promotes the route on its own). Each run is therefore timed
		// from outside: the router's own measure is inside this one, so a run
		// that took under 2 ms here was under the 2 ms bar there, and a route
		// promoted by such a run is promoted by the code under test. A run
		// that took 2 ms or more was stalled: that run alone is undone (the
		// promotion and the slow streak it left are dropped) and served again,
		// and the other runs, and the budget the stubbed clock holds, stay.
		withBudgetRig886(t, func(g *budgetRig886) string {
			// serveRoute serves GET /r with the route holding for hold, and
			// reports whether the runner stalled it, after undoing what that
			// run could have left.
			serveRoute := func(hold time.Duration) bool {
				g.routeHold.Store(int64(hold))
				start := time.Now()
				g.serveOn(t, 1, "/r")
				took := time.Since(start)
				g.routeHold.Store(0)
				if took < 2*time.Millisecond {
					return false
				}
				g.rt.promoted.Delete("/r")
				if v, ok := g.rt.slowStreak.Load("/r"); ok {
					v.(*atomic.Int32).Store(0)
				}
				return true
			}
			// stretched() would refuse the attempt for a hold near the 2 ms
			// bar: those holds were served again above, so it is not asked.
			defer g.routeLongest.Store(0)
			stalls := 0
			for held := 0; held < 20; {
				if stalls > 200 {
					return fmt.Sprintf("the runner stalled %d runs of 2 ms or more", stalls)
				}
				if serveRoute(700 * time.Microsecond) {
					stalls++
					continue
				}
				// A run that was not stalled is the code under test: a promotion
				// standing now is a real one, and the undo of a later stall
				// must not erase it.
				if g.rt.isPromoted("/r") || g.promoted() {
					return "a route run of 0.7 ms promoted the route, or the unmatched key"
				}
				if serveRoute(0) {
					stalls++
				}
				held++
				g.step(3 * time.Millisecond)
			}
			if g.rt.isPromoted("/r") || g.promoted() {
				return "the budget promoted a route, or the unmatched key, through a route's runs"
			}
			return ""
		})
	})
}

// ---- from unmatched_dispatch_852_test.go ----

// celeris#852, dispatch: an unmatched request runs the global middleware (and
// any NotFound / MethodNotAllowed handler), which can block as a route's
// chain can. Where the server dispatches async at all (the AsyncHandlers
// default, or, since celeris#886, any .Async() route under the sync default)
// it is dispatched adaptively: inline until a run of its chain blocks, then
// async, for 404s, 405s and the automatic OPTIONS answer alike. On a server
// with neither it runs inline.

// startStd852 starts s on the std engine (Start builds the unmatched chains
// and decides their dispatch, as on every engine) and returns its base URL
// and a client; the server stops at cleanup. The client keeps one
// connection, so a request is read only after the previous request's handler
// has returned (barrier852).
func startStd852(t *testing.T, s *Server) (string, *http.Client) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("server did not stop within 10s")
		}
	})
	base := "http://" + ln.Addr().String()
	tr := &http.Transport{MaxConnsPerHost: 1}
	t.Cleanup(tr.CloseIdleConnections)
	cl := &http.Client{Timeout: 5 * time.Second, Transport: tr}
	for deadline := time.Now().Add(5 * time.Second); ; {
		resp, err := cl.Get(base + "/ready-852")
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server not ready: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	return base, cl
}

// barrier852 returns once the server has finished the client's previous
// request. std flushes a response from inside the chain, before HandleStream
// times the run and promotes the unmatched chain, so the client can see the
// 404 before the run is recorded; the next request on the one connection is
// read only after that.
func barrier852(t *testing.T, cl *http.Client, base string) {
	t.Helper()
	get852(t, cl, "GET", base+"/ready-852")
}

// get852 sends one request and returns its status.
func get852(t *testing.T, cl *http.Client, method, url string) int {
	t.Helper()
	req, _ := http.NewRequest(method, url, nil)
	resp, err := cl.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// TestUnmatchedDispatchedLikeDefaultRoute852: after one unmatched request
// whose chain blocked (20 ms, over unmatchedImmediateThreshold), routeAsync, the
// engines' inline-or-async decision (H1 per request, H2 per stream), answers
// true for every unmatched request when the server default is async or a
// route is .Async() (celeris#886), and false when neither is so; routed
// requests are decided as before. Fast runs do not promote. (The startup
// probe, GET /ready-852, is itself an unmatched request: fast.)
func TestUnmatchedDispatchedLikeDefaultRoute852(t *testing.T) {
	block := func(c *Context) {
		if c.Path() == "/block" {
			time.Sleep(20 * time.Millisecond)
		}
	}
	unmatched := [][2]string{
		{"GET", "/nope"},     // 404
		{"HEAD", "/nope"},    // 404
		{"PURGE", "/nope"},   // 404, custom method
		{"DELETE", "/ping"},  // 405
		{"OPTIONS", "/ping"}, // the automatic OPTIONS answer
	}
	for _, tc := range []struct {
		name         string
		async        bool // Config.AsyncHandlers
		asyncRoute   bool // an .Async() route, GET /db
		blocker      string
		wantPromoted bool
	}{
		{"async-default/global-middleware-blocks", true, true, "middleware", true},
		{"async-default/notfound-handler-blocks", true, true, "notfound", true},
		{"sync-default/async-route/global-middleware-blocks", false, true, "middleware", true},
		{"sync-default/async-route/notfound-handler-blocks", false, true, "notfound", true},
		{"sync-default/no-async-route/global-middleware-blocks", false, false, "middleware", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			newServer := func() (*router, string, *http.Client) {
				s := New(Config{Engine: Std, AsyncHandlers: tc.async})
				if tc.blocker == "middleware" {
					s.Use(func(c *Context) error { block(c); return c.Next() })
				} else {
					s.NotFound(func(c *Context) error { block(c); return c.String(404, "nf") })
				}
				s.GET("/ping", func(c *Context) error { return c.String(200, "pong") })
				if tc.asyncRoute {
					s.GET("/db", func(c *Context) error { return c.String(200, "db") }).Async()
				}
				base, cl := startStd852(t, s)
				return s.router, base, cl
			}
			// The fast phase is timed against unmatchedImmediateThreshold (10 ms). On a
			// slow runner (coverage instrumentation) a fast run can exceed it and
			// promote the route, so the phase is retried on a fresh server, up to
			// five attempts. Only promotion on every attempt fails it.
			var rt *router
			var base string
			var cl *http.Client
			for attempt := 1; ; attempt++ {
				rt, base, cl = newServer()
				for range 3 {
					if st := get852(t, cl, "GET", base+"/nope"); st != 404 {
						t.Fatalf("GET /nope: %d, want 404", st)
					}
				}
				var promoted []string
				for _, rq := range unmatched {
					if rt.routeAsync(rq[0], rq[1]) {
						promoted = append(promoted, rq[0]+" "+rq[1])
					}
				}
				if len(promoted) == 0 {
					break
				}
				if attempt == 5 {
					t.Fatalf("after fast runs on each of %d fresh servers, routeAsync was true for %v, want false (inline until a run blocks)", attempt, promoted)
				}
				t.Logf("attempt %d: fast runs promoted %v on a slow run; retrying on a fresh server", attempt, promoted)
			}
			if st := get852(t, cl, "GET", base+"/block"); st != 404 {
				t.Fatalf("GET /block: %d, want 404", st)
			}
			barrier852(t, cl, base)
			for _, rq := range unmatched {
				if got := rt.routeAsync(rq[0], rq[1]); got != tc.wantPromoted {
					t.Errorf("after a blocking run: routeAsync(%s %s) = %v, want %v", rq[0], rq[1], got, tc.wantPromoted)
				}
			}
			for _, rq := range []struct {
				method, path string
				want         bool
			}{{"GET", "/ping", false}, {"HEAD", "/ping", false}, {"GET", "/db", true}} {
				if rq.path == "/db" && !tc.asyncRoute {
					continue
				}
				if got := rt.routeAsync(rq.method, rq.path); got != rq.want {
					t.Errorf("routed: routeAsync(%s %s) = %v, want %v", rq.method, rq.path, got, rq.want)
				}
			}
		})
	}
}

// TestUnmatchedDispatchWithoutRoutes852: with the async default and global
// middleware but no route at all, hasAsyncRoutes (which gates the H2
// processor's per-stream question) is true, so an unmatched stream whose
// chain blocked is not run inline either; and with no adaptive route (only
// an explicit .Async() one) the settle re-opener (celeris#592) still runs,
// for the unmatched chain.
func TestUnmatchedDispatchWithoutRoutes852(t *testing.T) {
	s := New(Config{Engine: Std, AsyncHandlers: true})
	s.Use(func(c *Context) error {
		if c.Path() == "/block" {
			time.Sleep(20 * time.Millisecond)
		}
		return c.Next()
	})
	base, cl := startStd852(t, s)
	if !s.router.hasAsyncRoutes() {
		t.Error("hasAsyncRoutes = false with the async default and a global middleware: H2 would never ask routeAsync")
	}
	get852(t, cl, "GET", base+"/block")
	barrier852(t, cl, base)
	if !s.router.routeAsync("GET", "/anything") {
		t.Error("routeAsync(GET /anything) = false after a blocking run, want true")
	}

	s2 := New(Config{Engine: Std, AsyncHandlers: true})
	s2.Use(func(c *Context) error { return c.Next() })
	s2.GET("/db", func(c *Context) error { return nil }).Async() // explicit: not adaptive
	startStd852(t, s2)
	s2.router.reopenMu.Lock()
	running := s2.router.reopenStop != nil
	s2.router.reopenMu.Unlock()
	if !running {
		t.Error("settle re-opener not started: a settled unmatched chain would never be re-timed (celeris#592)")
	}
}

// TestUnmatchedBuiltinAnswerNotTimed852: with the async default but nothing
// in the unmatched chain except the built-in answer (no global middleware, no
// NotFound / MethodNotAllowed handler), which cannot block, unmatched requests
// stay on the inline path untimed, as before.
func TestUnmatchedBuiltinAnswerNotTimed852(t *testing.T) {
	s := New(Config{Engine: Std, AsyncHandlers: true})
	s.GET("/ping", func(c *Context) error { return c.String(200, "pong") })
	base, cl := startStd852(t, s)
	for range 10 {
		get852(t, cl, "GET", base+"/nope")
	}
	barrier852(t, cl, base)
	if _, timed := s.router.fastStreak.Load("<unmatched>"); timed {
		t.Error("the built-in 404 was timed as an adaptive chain")
	}
	if s.router.routeAsync("GET", "/nope") {
		t.Error("routeAsync(GET /nope) = true for the built-in answer")
	}
}

// TestAsyncHandlersReadWhileStarting852: a driver opened WithEngine(srv)
// calls Server.AsyncHandlers first, possibly while Start runs on another
// goroutine with nothing ordering the two. With the sync default and no async
// route that call reads router.unmatchedAdaptive, so Start must not write it
// then; with the async default, or with an async route (celeris#886: Start
// writes the flag then), it returns before reading it. Under -race a read that
// races Start's write is a DATA RACE report, which fails the test.
func TestAsyncHandlersReadWhileStarting852(t *testing.T) {
	for _, tc := range []struct {
		name  string
		async bool // Config.AsyncHandlers
		mw    bool // a global middleware
		route bool // an .Async() route
		want  bool // AsyncHandlers()
	}{
		{"sync-default", false, false, false, false},
		{"sync-default/global-middleware", false, true, false, false},
		{"sync-default/async-route/global-middleware", false, true, true, true},
		{"async-default/global-middleware", true, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{Engine: Std, AsyncHandlers: tc.async})
			if tc.mw {
				s.Use(func(c *Context) error { return c.Next() })
			}
			if tc.route {
				s.GET("/db", func(c *Context) error { return nil }).Async()
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
			for deadline := time.Now().Add(200 * time.Millisecond); time.Now().Before(deadline); {
				if got := s.AsyncHandlers(); got != tc.want {
					t.Errorf("AsyncHandlers() = %v during Start, want %v", got, tc.want)
					break
				}
			}
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Error("server did not stop within 10s")
			}
		})
	}
}

// TestDetachedRequestNotAnsweredOnErrorOrPanic852: a global middleware
// detaches the request and returns without Next (a Use-mounted websocket or
// sse middleware does); a later global middleware returns an error or
// panics. Neither the error path nor the panic path writes a response under
// the detached request, routed or not; the OnError handler is still called.
func TestDetachedRequestNotAnsweredOnErrorOrPanic852(t *testing.T) {
	for _, shape := range []string{"error", "panic"} {
		for _, path := range []string{"/missing", "/exists"} {
			t.Run(shape+path, func(t *testing.T) {
				var done func()
				var onError []error
				s := New(Config{Logger: slog.New(slog.DiscardHandler)}) // the panic arm logs a stack
				s.OnError(func(c *Context, err error) {
					onError = append(onError, err)
					_ = c.String(500, "from OnError") // refused: ErrDetached
				})
				// Detaching answers the request (celeris#927): the middleware
				// calls Next itself so that the next one still runs.
				s.Use(func(c *Context) error { done = c.Detach(); return c.Next() })
				s.Use(func(*Context) error {
					if shape == "panic" {
						panic("after detach")
					}
					return NewHTTPError(429, "Too Many Requests")
				})
				s.GET("/exists", func(c *Context) error { return c.String(200, "ok") })
				st, _ := newTestStream("GET", path)
				rw := &recordingRW852{}
				st.ResponseWriter = rw
				if err := (&routerAdapter{server: s, errorHandler: s.errorHandler}).HandleStream(context.Background(), st); err != nil {
					t.Fatalf("HandleStream: %v", err)
				}
				if done == nil {
					t.Fatal("the detaching middleware did not run")
				}
				done()
				st.Release()
				if len(rw.writes) != 0 {
					t.Errorf("%d responses written under the detached request, want 0: %+v", len(rw.writes), rw.writes)
				}
				if shape == "error" {
					var he *HTTPError
					if len(onError) != 1 || !errors.As(onError[0], &he) || he.Code != 429 {
						t.Errorf("OnError saw %v, want the 429 once", onError)
					}
				}
			})
		}
	}
}

// TestUnmatchedOptionsWalksTheRouterOnce889 (celeris#889 item 4): an OPTIONS
// request no OPTIONS route answers asks the router what the path allows once;
// an empty answer means the path has no route at all, and the 404 follows
// without a second walk of every method tree. The statuses and the Allow
// header are those of celeris#421 / celeris#852; the cost bound is the proof
// of the single walk: an unrouted OPTIONS costs what an unrouted GET does.
func TestUnmatchedOptionsWalksTheRouterOnce889(t *testing.T) {
	s := New(Config{})
	s.GET("/exists", func(c *Context) error { return c.String(200, "ok") })
	s.POST("/exists", func(c *Context) error { return c.String(200, "ok") })
	ra := &routerAdapter{server: s}
	ra.buildUnmatchedChains()
	do := func(method, path string) *mockResponseWriter {
		st, rw := newTestStream(method, path)
		defer st.Release()
		_ = ra.HandleStream(context.Background(), st)
		return rw
	}
	allow := func(rw *mockResponseWriter) string {
		for _, h := range rw.headers {
			if h[0] == "allow" {
				return h[1]
			}
		}
		return ""
	}

	if rw := do("OPTIONS", "/missing"); rw.status != 404 || allow(rw) != "" {
		t.Errorf("OPTIONS /missing = %d allow %q, want 404 without Allow", rw.status, allow(rw))
	}
	if rw := do("OPTIONS", "/exists"); rw.status != 200 || allow(rw) != "GET, POST, HEAD, OPTIONS" {
		t.Errorf("OPTIONS /exists = %d allow %q, want 200 with GET, POST, HEAD, OPTIONS", rw.status, allow(rw))
	}
	if rw := do("PUT", "/exists"); rw.status != 405 || allow(rw) != "GET, POST, HEAD, OPTIONS" {
		t.Errorf("PUT /exists = %d allow %q, want 405 with GET, POST, HEAD, OPTIONS", rw.status, allow(rw))
	}
	if rw := do("GET", "/missing"); rw.status != 404 {
		t.Errorf("GET /missing = %d, want 404", rw.status)
	}

	// What handleUnmatched relies on: with except "", a routed path always
	// lists OPTIONS, so an empty list means no route at all.
	if got := s.router.allowedMethods("/exists", ""); !slices.Contains(got, "OPTIONS") {
		t.Errorf("allowedMethods(/exists, \"\") = %q, want OPTIONS among them", got)
	}
	if got := s.router.allowedMethods("/missing", ""); len(got) != 0 {
		t.Errorf("allowedMethods(/missing, \"\") = %q, want none", got)
	}

	// One walk: with many custom-method trees (what a walk costs scales with
	// the trees; the request's own cost does not) the unrouted OPTIONS costs
	// about what the unrouted GET does, not twice it. The least of several
	// windows is the cost of the call alone.
	for i := range 400 {
		s.Handle("X"+strconv.Itoa(i), "/custom/"+strconv.Itoa(i), func(c *Context) error { return nil })
	}
	// The GET and the OPTIONS windows alternate within each round, so a drift
	// of the host (a frequency step, a neighbour waking) falls on both and
	// not on one half; a second attempt before failing absorbs a burst that
	// still lands on one of them (a regression costs about twice in every
	// attempt).
	if testing.Short() {
		return
	}
	var get, opts time.Duration
	var ratio float64
	for attempt := 1; attempt <= 2; attempt++ {
		get, opts = time.Duration(math.MaxInt64), time.Duration(math.MaxInt64)
		for range 15 {
			for _, m := range []string{"GET", "OPTIONS"} {
				t0 := time.Now()
				for range 200 {
					do(m, "/missing")
				}
				d := time.Since(t0)
				if m == "GET" {
					get = min(get, d)
				} else {
					opts = min(opts, d)
				}
			}
		}
		ratio = float64(opts) / float64(get)
		t.Logf("attempt %d: 200 unrouted requests, least of 15 windows: GET %v, OPTIONS %v (ratio %.2f)", attempt, get, opts, ratio)
		if ratio <= 1.5 {
			return
		}
	}
	t.Errorf("unrouted OPTIONS costs %v, GET %v (ratio %.2f, twice): the router walked more than once", opts, get, ratio)
}

// ---- from unmatched_global_middleware_852_test.go ----

// celeris#852: the global middleware (Server.Use) runs for a request no route
// matches, before its 404 or 405 answer, with or without a NotFound /
// MethodNotAllowed handler; the answer itself is unchanged.

// recordingRW852 records every response written to the stream.
type recordingRW852 struct {
	writes []recordedResponse852
}

type recordedResponse852 struct {
	status  int
	headers [][2]string
	body    string
}

func (r *recordingRW852) WriteResponse(_ *stream.Stream, status int, headers [][2]string, body []byte) error {
	r.writes = append(r.writes, recordedResponse852{status, append([][2]string(nil), headers...), string(body)})
	return nil
}

func (r recordedResponse852) header(k string) []string {
	var v []string
	for _, h := range r.headers {
		if h[0] == k {
			v = append(v, h[1])
		}
	}
	return v
}

// serve852 runs one request through a bare adapter, as the other tests of
// this package do (handleUnmatched builds the chains per request; the chains
// Start builds are covered by the live-server tests in
// test/server/unmatched_mounts_852_test.go), and returns what it wrote, keyed by the arm
// name the assertions print.
func serve852(t *testing.T, s *Server, method, path string) map[string]*recordingRW852 {
	t.Helper()
	st, _ := newTestStream(method, path)
	rw := &recordingRW852{}
	st.ResponseWriter = rw
	if err := (&routerAdapter{server: s}).HandleStream(context.Background(), st); err != nil {
		t.Fatalf("%s %s: HandleStream: %v", method, path, err)
	}
	st.Release()
	return map[string]*recordingRW852{"adapter": rw}
}

// one852 returns the single response rw recorded, failing on zero or several.
func one852(t *testing.T, desc string, rw *recordingRW852) recordedResponse852 {
	t.Helper()
	if len(rw.writes) != 1 {
		t.Fatalf("%s: %d responses written, want 1: %+v", desc, len(rw.writes), rw.writes)
	}
	return rw.writes[0]
}

// TestGlobalMiddlewareRunsOnUnmatched852: a 404 and a 405 run the global
// middleware, which sees the request and can set a header, and the answer is
// the one the server gives without middleware: the built-in 404 / 405 (with
// the Allow list) or the custom handler's.
func TestGlobalMiddlewareRunsOnUnmatched852(t *testing.T) {
	for _, custom := range []bool{false, true} {
		name := "builtin"
		if custom {
			name = "custom-handlers"
		}
		t.Run(name, func(t *testing.T) {
			var seen []string
			s := New(Config{})
			s.Use(func(c *Context) error {
				seen = append(seen, c.Method()+" "+c.Path())
				c.SetHeader("x-global", "ran")
				return c.Next()
			})
			s.GET("/exists", func(c *Context) error { return c.String(200, "ok") })
			want404, want405 := "404 Not Found", "405 Method Not Allowed"
			if custom {
				s.NotFound(func(c *Context) error { return c.String(404, "custom 404") })
				s.MethodNotAllowed(func(c *Context) error { return c.String(405, "custom 405") })
				want404, want405 = "custom 404", "custom 405"
			}
			for _, rq := range []struct {
				method, path, body string
				status             int
			}{
				{"GET", "/missing", want404, 404},
				{"HEAD", "/missing", want404, 404},
				{"POST", "/exists", want405, 405},
			} {
				for arm, rw := range serve852(t, s, rq.method, rq.path) {
					desc := arm + " " + rq.method + " " + rq.path
					r := one852(t, desc, rw)
					if r.status != rq.status || r.body != rq.body {
						t.Errorf("%s: %d %q, want %d %q", desc, r.status, r.body, rq.status, rq.body)
					}
					if g := r.header("x-global"); len(g) != 1 || g[0] != "ran" {
						t.Errorf("%s: x-global %v: the global middleware did not run", desc, g)
					}
					if !custom {
						if ct := r.header("content-type"); len(ct) != 1 || ct[0] != "text/plain" {
							t.Errorf("%s: content-type %v, want [text/plain]", desc, ct)
						}
					}
					allow := r.header("allow")
					switch {
					case rq.status == 405 && (len(allow) != 1 || !strings.Contains(allow[0], "GET") || strings.Contains(allow[0], "POST")):
						t.Errorf("%s: Allow %v, want one header listing GET and not POST", desc, allow)
					case rq.status == 404 && len(allow) != 0:
						t.Errorf("%s: Allow %v on a 404", desc, allow)
					}
				}
			}
			if len(seen) != 3 {
				t.Errorf("the global middleware saw %d unmatched requests, want 3: %v", len(seen), seen)
			}
		})
	}
}

// answering852 serves /docs/ itself without calling Next, as swagger, pprof
// and the other path-prefix middlewares do: that does not stop the chain.
func answering852(c *Context) error {
	if strings.HasPrefix(c.Path(), "/docs/") {
		return c.String(200, "docs page")
	}
	return c.Next()
}

// buffering852 captures the response the rest of the chain writes and sends
// it on the way out, as compress, etag or cache do.
func buffering852(c *Context) error {
	c.BufferResponse()
	err := c.Next()
	if ferr := c.FlushResponse(); ferr != nil && err == nil {
		err = ferr
	}
	return err
}

// bufferingNoFlush852 captures the response and leaves the send to the
// server, which flushes a captured response after the chain.
func bufferingNoFlush852(c *Context) error {
	c.BufferResponse()
	return c.Next()
}

// TestUseMountedMiddlewareAnswersUnmatched852: a Use-mounted middleware that
// serves its own path answers it with no route for it, directly and behind
// a buffering middleware (one that flushes, one that leaves the flush to the
// server); the not-found end of the chain (built-in or custom) does not
// answer again, overwrite the buffered page, or hand the middleware above an
// error. Other paths still get the 404.
func TestUseMountedMiddlewareAnswersUnmatched852(t *testing.T) {
	for _, buffer := range []string{"direct", "buffered", "buffered-no-flush"} {
		for _, custom := range []bool{false, true} {
			name := buffer + "/" + map[bool]string{false: "builtin", true: "custom-handlers"}[custom]
			t.Run(name, func(t *testing.T) {
				var outerErrs []error
				s := New(Config{})
				s.Use(func(c *Context) error {
					err := c.Next()
					outerErrs = append(outerErrs, err)
					return err
				})
				switch buffer {
				case "buffered":
					s.Use(buffering852)
				case "buffered-no-flush":
					s.Use(bufferingNoFlush852)
				}
				s.Use(answering852)
				s.GET("/exists", func(c *Context) error { return c.String(200, "ok") })
				want404 := "404 Not Found"
				if custom {
					s.NotFound(func(c *Context) error { return c.String(404, "custom 404") })
					s.MethodNotAllowed(func(c *Context) error { return c.String(405, "custom 405") })
					want404 = "custom 404"
				}
				for _, rq := range []struct {
					method, path, body string
					status             int
				}{
					{"GET", "/docs/index", "docs page", 200},
					{"GET", "/elsewhere", want404, 404},
				} {
					for arm, rw := range serve852(t, s, rq.method, rq.path) {
						desc := arm + " " + rq.method + " " + rq.path
						r := one852(t, desc, rw)
						if r.status != rq.status || r.body != rq.body {
							t.Errorf("%s: %d %q, want %d %q", desc, r.status, r.body, rq.status, rq.body)
						}
					}
				}
				for i, err := range outerErrs {
					if err != nil {
						t.Errorf("request %d: the outermost middleware got %v from Next, want nil", i, err)
					}
				}
				if len(outerErrs) != 2 {
					t.Errorf("the outermost middleware ran %d times, want 2", len(outerErrs))
				}
			})
		}
	}
}

// TestUnmatchedNothingAnsweredFallsBack852: when nothing in the chain answers
// (a middleware aborts without writing, or the custom handler writes
// nothing), the built-in 404 / 405 is still sent, once, with one Allow
// header on the 405.
func TestUnmatchedNothingAnsweredFallsBack852(t *testing.T) {
	for _, shape := range []string{"middleware-aborts", "custom-handlers-write-nothing"} {
		t.Run(shape, func(t *testing.T) {
			s := New(Config{})
			if shape == "middleware-aborts" {
				s.Use(func(c *Context) error { c.Abort(); return nil })
			} else {
				s.NotFound(func(*Context) error { return nil })
				s.MethodNotAllowed(func(*Context) error { return nil })
			}
			s.GET("/exists", func(c *Context) error { return c.String(200, "ok") })
			for _, rq := range []struct {
				method, path, body string
				status             int
			}{
				{"GET", "/missing", "404 Not Found", 404},
				{"POST", "/exists", "405 Method Not Allowed", 405},
			} {
				for arm, rw := range serve852(t, s, rq.method, rq.path) {
					desc := arm + " " + rq.method + " " + rq.path
					r := one852(t, desc, rw)
					if r.status != rq.status || r.body != rq.body {
						t.Errorf("%s: %d %q, want %d %q", desc, r.status, r.body, rq.status, rq.body)
					}
					if n := len(r.header("allow")); rq.status == 405 && n != 1 {
						t.Errorf("%s: %d Allow headers, want 1: %v", desc, n, r.headers)
					}
				}
			}
		})
	}
}

// TestGlobalMiddlewareErrorAnswersUnmatched852: an error a global middleware
// returns for an unmatched request is answered like one for a routed request
// (an authentication middleware's 401 instead of the 404).
func TestGlobalMiddlewareErrorAnswersUnmatched852(t *testing.T) {
	s := New(Config{})
	s.Use(func(*Context) error { return NewHTTPError(401, "Unauthorized") })
	s.GET("/exists", func(c *Context) error { return c.String(200, "ok") })
	for _, rq := range [][2]string{{"GET", "/missing"}, {"POST", "/exists"}, {"GET", "/exists"}} {
		for arm, rw := range serve852(t, s, rq[0], rq[1]) {
			desc := arm + " " + rq[0] + " " + rq[1]
			if r := one852(t, desc, rw); r.status != 401 || r.body != "Unauthorized" {
				t.Errorf("%s: %d %q, want 401 Unauthorized", desc, r.status, r.body)
			}
		}
	}
}

// TestUnmatchedDetachedByMiddlewareNotAnswered852: a global middleware that
// takes a request over (Detach, as a WebSocket or SSE middleware does) owns
// its response: nothing in the not-found chain writes one.
func TestUnmatchedDetachedByMiddlewareNotAnswered852(t *testing.T) {
	for _, custom := range []bool{false, true} {
		t.Run(map[bool]string{false: "builtin", true: "custom-handlers"}[custom], func(t *testing.T) {
			var done func()
			s := New(Config{})
			s.Use(func(c *Context) error {
				if c.Path() == "/live" {
					done = c.Detach()
					return nil
				}
				return c.Next()
			})
			if custom {
				s.NotFound(func(c *Context) error { return c.String(404, "custom 404") })
			}
			s.GET("/exists", func(c *Context) error { return c.String(200, "ok") })
			rws := serve852(t, s, "GET", "/live")
			if done == nil {
				t.Fatal("the middleware did not run for the unmatched request")
			}
			done()
			for arm, rw := range rws {
				if len(rw.writes) != 0 {
					t.Errorf("%s: %d responses written for a detached request, want 0: %+v", arm, len(rw.writes), rw.writes)
				}
			}
		})
	}
}

// TestAutoOptionsAfterAnsweringMiddleware852: the automatic OPTIONS answer
// (celeris#421) is the same kind of chain end: a global middleware that answers
// an OPTIONS request without calling Next (as cors does for a preflight) is not
// answered again and the middleware above it gets nil from Next, and one that
// takes the request over gets no response written for it.
func TestAutoOptionsAfterAnsweringMiddleware852(t *testing.T) {
	for _, shape := range []string{"answers", "detaches"} {
		t.Run(shape, func(t *testing.T) {
			var outerErrs []error
			var done func()
			s := New(Config{})
			s.Use(func(c *Context) error {
				err := c.Next()
				outerErrs = append(outerErrs, err)
				return err
			})
			s.Use(func(c *Context) error {
				if c.Method() != "OPTIONS" {
					return c.Next()
				}
				if shape == "detaches" {
					done = c.Detach()
					return nil
				}
				return c.NoContent(204)
			})
			s.GET("/hello", func(c *Context) error { return c.String(200, "hi") })
			rws := serve852(t, s, "OPTIONS", "/hello")
			if done != nil {
				done()
			}
			for arm, rw := range rws {
				want := 1
				if shape == "detaches" {
					want = 0
				}
				if len(rw.writes) != want {
					t.Fatalf("%s: %d responses written, want %d: %+v", arm, len(rw.writes), want, rw.writes)
				}
				if want == 1 && rw.writes[0].status != 204 {
					t.Errorf("%s: status %d, want the middleware's 204", arm, rw.writes[0].status)
				}
			}
			if len(outerErrs) != 1 || outerErrs[0] != nil {
				t.Errorf("the outermost middleware got %v from Next, want [<nil>]", outerErrs)
			}
		})
	}
}

// ---- from unmatched_immediate_threshold_886_test.go ----

// celeris#886: the unmatched key is promoted on ONE run only when that run is
// over unmatchedImmediateThreshold (10 ms), not over adaptiveBlockingThreshold
// (2 ms): a single run of 2 to 4 ms of the chain every unmatched request
// shares is a GC pause or a preemption far more often than a blocking chain. A
// run between adaptivePromoteThreshold (300 us) and the 10 ms goes to the
// streak, adaptivePromoteStreak (8) consecutive runs. A route's key keeps 2 ms.
//
// The runs are served through HandleStream, the way an engine does, and timed
// by the chain's own hold, as in the other 886 tests: handler.go reads the
// wall clock directly, so there is no clock to step. A hold is a lower bound
// (a sleep returns after at least d, a spin after d), which makes every
// "promotes" assertion hold on any runner. The "does not promote" assertions need the run to stay
// under 10 ms, which a stalled runner can spoil, so the chain measures its own
// sleeps and an attempt in which one came near the bar is thrown away and
// repeated on a fresh server (the 852 fast phase does the same); it fails
// only when every attempt fails. None of these tests skips.

const holdPrefix886 = "/hold/"

// holdRig886 is a server, built the way Start builds it under the AsyncHandlers
// default, whose global middleware sleeps for the duration the unmatched
// request's path names ("/hold/3ms"), and whose route GET /r sleeps for
// routeHold.
type holdRig886 struct {
	ra        *routerAdapter
	rt        *router
	routeHold atomic.Int64 // ns the route GET /r sleeps
	longest   atomic.Int64 // ns, the longest sleep the chain measured on a path under holdPrefix886
	// routeLongest is the longest sleep of GET /r measured among those meant
	// to stay under the route's 2 ms bar (a hold under 2 ms), in ns.
	routeLongest atomic.Int64
	// holdSum is the sum of the sleeps and spins the chain measured on paths
	// under holdPrefix886 since the rig was built, in ns. holdSumBar, when not
	// 0, is the sum above which stretched() refuses the attempt: see
	// guardHoldSum.
	holdSum    atomic.Int64
	holdSumBar atomic.Int64
}

// spinOrSleep886 holds the calling handler for d and returns how long it measured.
// A hold under 2 ms spins, one of 2 ms or more sleeps. A sleep this short is
// not reliable on a loaded runner: on the Coverage job (-race, coverage) a
// 0.7 ms sleep ran 2.5 to 5.4 ms in six attempts in a row, because it wakes
// through the timer and the netpoller and then waits for a CPU. A spin keeps
// its CPU, so the run is as long as asked, and one that is much longer needs a
// real stall, which the stretched guard sees and discards.
func spinOrSleep886(d time.Duration) time.Duration {
	start := time.Now()
	if d < 2*time.Millisecond {
		for time.Since(start) < d {
		}
	} else {
		time.Sleep(d)
	}
	return time.Since(start)
}

// guardHoldSum makes stretched() refuse an attempt in which the chain's holds
// add up to more than 8 ms, which is 80 % of unmatchedBudget (10 ms of slow
// runs within 100 ms on one loop; the 10 ms is written out, as the other bars
// are). The tests that serve without a worker id share one budget slot, and
// the product sums the slow runs it measures, which are a little longer than
// the holds (they include the dispatch around the hold). Seven holds of 0.8 ms
// come to 5.6 ms, so a stall of about 4.4 ms less the dispatch time on them
// would reach the budget and promote "before the streak" with no single hold
// near 10 ms, which the longest-hold check does not see. The 20 % left over is
// for the dispatch time of the runs; it is the margin the guard on one run has
// (9 ms of 10). Call it only when the attempt is about to report such an early
// promotion: a stall can only add one, never hide one, so an attempt that did
// not promote is valid however long its holds were (an 8 ms bar over the eight
// holds of the 800us case, 6.4 ms, left 1.6 ms, less than one stall of the
// Coverage runner: main 45d173f0 went red on it).
func (g *holdRig886) guardHoldSum() { g.holdSumBar.Store(int64(8 * time.Millisecond)) }

func newHoldRig886(t *testing.T) *holdRig886 {
	t.Helper()
	g := &holdRig886{}
	s := New(Config{AsyncHandlers: true})
	s.Use(func(c *Context) error {
		if name, ok := strings.CutPrefix(c.Path(), holdPrefix886); ok {
			d, err := time.ParseDuration(name)
			if err != nil {
				return err
			}
			got := int64(spinOrSleep886(d))
			g.holdSum.Add(got)
			if got > g.longest.Load() {
				g.longest.Store(got)
			}
		}
		return c.Next()
	})
	s.GET("/r", func(c *Context) error {
		if d := time.Duration(g.routeHold.Load()); d > 0 {
			got := int64(spinOrSleep886(d))
			if d < 2*time.Millisecond && got > g.routeLongest.Load() {
				g.routeLongest.Store(got)
			}
		}
		return c.String(200, "ok")
	})
	g.ra = &routerAdapter{server: s}
	g.ra.buildUnmatchedChains()
	g.rt = s.router
	if !g.rt.unmatchedAdaptive {
		t.Fatal("the unmatched chain is not adaptive under AsyncHandlers with a global middleware")
	}
	return g
}

// serve serves one request of method GET to path, through HandleStream.
func (g *holdRig886) serve(t *testing.T, path string) {
	t.Helper()
	st, _ := newTestStream("GET", path)
	if err := g.ra.HandleStream(context.Background(), st); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	st.Release()
}

// stretched reports whether a sleep of the chain came within 1 ms of 10 ms, or
// a sleep of the route meant to stay under its 2 ms bar came within 0.2 ms of
// it, or (when guardHoldSum was called) the chain's holds add up to more than
// 8 ms, so a run meant to stay under a bar may not have. The 10 ms and the 2 ms
// are written out, not read from the constants: the tests say what the bars
// must be.
func (g *holdRig886) stretched() bool {
	bar := g.holdSumBar.Load()
	return time.Duration(g.longest.Load()) > 9*time.Millisecond ||
		time.Duration(g.routeLongest.Load()) > 1800*time.Microsecond ||
		(bar > 0 && g.holdSum.Load() > bar)
}

// repeat886 runs attempt on up to six fresh servers. An attempt returns
// the problem it found ("" for none); g.stretched() says whether a stall
// stretched its runs.
// The test passes on the first attempt that was not stretched and found no
// problem, and fails with the last problem when none did.
func repeat886(t *testing.T, attempt func(g *holdRig886) (problem string)) {
	t.Helper()
	last := "every attempt was stretched by a stall of the runner"
	for n := 1; n <= 6; n++ {
		g := newHoldRig886(t)
		problem := attempt(g)
		switch {
		case g.stretched():
			t.Logf("attempt %d: a hold came near a bar (chain %v of 10 ms, route %v of 2 ms, holds summed %v of 8 ms where guarded); retrying on a fresh server", n, time.Duration(g.longest.Load()), time.Duration(g.routeLongest.Load()), time.Duration(g.holdSum.Load()))
		case problem == "":
			return
		default:
			last = problem
			t.Logf("attempt %d: %s; retrying on a fresh server", n, problem)
		}
	}
	t.Fatal(last)
}

// TestUnmatchedIsolatedRunUnder10msDoesNotPromote886 is the false promotion
// the threshold exists for: one run of 3 or 4 ms, with fast runs before and
// after it, leaves the unmatched key unpromoted and the dispatch inline. On r6
// (2 ms) the 3 ms run promoted it, and it stayed on the goroutine path for
// adaptivePromoteTTL.
func TestUnmatchedIsolatedRunUnder10msDoesNotPromote886(t *testing.T) {
	for _, hold := range []string{"3ms", "4ms"} {
		t.Run(hold, func(t *testing.T) {
			repeat886(t, func(g *holdRig886) string {
				for range 4 {
					g.serve(t, "/nope")
				}
				g.serve(t, holdPrefix886+hold)
				if g.rt.isPromoted(unmatchedAdaptiveKey) {
					return "one " + hold + " unmatched run promoted the unmatched key"
				}
				if g.rt.routeAsync("GET", "/nope") {
					return "routeAsync(GET /nope) = true after one " + hold + " unmatched run"
				}
				for range 4 {
					g.serve(t, "/nope")
				}
				if g.rt.isPromoted(unmatchedAdaptiveKey) {
					return "fast runs after one " + hold + " run promoted the unmatched key"
				}
				return ""
			})
		})
	}
}

// TestUnmatchedBlockerPromotesAfterTheStreak886: a chain that blocks 500 or
// 800 us on every run (over adaptivePromoteThreshold, and too short for the
// per-loop budget of unmatched_budget_886_test.go to reach 10 ms in fewer runs
// than the streak) is promoted by the streak: not after any of the first
// adaptivePromoteStreak-1 runs, and by the adaptivePromoteStreak-th. The 5 ms
// case of option A (promoted on the 8th run) is now promoted on the 2nd by the
// budget: TestUnmatchedBlockerOnEveryRunPromotesOnTheSecond886. On r6 a
// chain over 2 ms promoted on run 1; these two do not.
func TestUnmatchedBlockerPromotesAfterTheStreak886(t *testing.T) {
	for _, hold := range []string{"500us", "800us"} {
		t.Run(hold, func(t *testing.T) {
			repeat886(t, func(g *holdRig886) string {
				// The first adaptivePromoteStreak-1 runs are served with no
				// worker id, so they share one budget slot on the real clock.
				for run := 1; run < adaptivePromoteStreak; run++ {
					g.serve(t, holdPrefix886+hold)
					if g.rt.isPromoted(unmatchedAdaptiveKey) {
						// A stall can only make runs longer, so it can only cause
						// this promotion (the budget reaching 10 ms), never hide
						// one: the attempt is refused here only, when the holds
						// served so far sum near the budget, and the runs that
						// stayed unpromoted are valid on a stalled runner.
						g.guardHoldSum()
						return fmt.Sprintf("promoted after %d runs of %s, before the streak of %d", run, hold, adaptivePromoteStreak)
					}
				}
				// The streak's run is served on loop 1, a budget slot of its own
				// (the others went to the slot of a stream with no worker id):
				// the budget is per slot but the streak is one count for the key,
				// so a promotion on this run is the streak's, not the budget's.
				(&budgetRig886{holdRig886: g}).serveOn(t, 1, holdPrefix886+hold)
				if !g.rt.isPromoted(unmatchedAdaptiveKey) {
					return fmt.Sprintf("not promoted after the streak of %d runs of %s", adaptivePromoteStreak, hold)
				}
				if !g.rt.routeAsync("GET", "/nope") {
					return "routeAsync(GET /nope) = false after the streak"
				}
				return ""
			})
		})
	}
}

// TestUnmatchedHoldRigRefusesHoldsSummingNearTheBudget886 is the guard of the
// test above: an attempt that served 17 holds of 0.5 ms (8.5 ms or more, a
// hold lasts at least what it was asked) is refused by stretched() and
// repeat886 runs the next attempt on a fresh server, even though no single
// hold is near 10 ms and the attempt found no problem.
func TestUnmatchedHoldRigRefusesHoldsSummingNearTheBudget886(t *testing.T) {
	g := newHoldRig886(t)
	for range 17 {
		g.serve(t, holdPrefix886+"500us")
	}
	g.guardHoldSum()
	if !g.stretched() {
		t.Fatalf("holds that sum %v (over 8 ms) were not refused", time.Duration(g.holdSum.Load()))
	}
	attempts := 0
	repeat886(t, func(g *holdRig886) string {
		attempts++
		g.guardHoldSum()
		n := 1
		if attempts == 1 {
			n = 17
		}
		for range n {
			g.serve(t, holdPrefix886+"500us")
		}
		return ""
	})
	if attempts < 2 {
		t.Fatalf("an attempt with holds summing over 8 ms was accepted (%d attempts)", attempts)
	}
}

// TestUnmatchedBlockerOver10msPromotesOnOneRun886: a chain that blocks 12, 50
// or 300 ms is promoted by its first run, with no streak, and the matched
// route stays inline. A sleep lasts at least its duration, so this holds on
// any runner. It passes on r6 too (over 2 ms as well).
func TestUnmatchedBlockerOver10msPromotesOnOneRun886(t *testing.T) {
	for _, hold := range []string{"12ms", "50ms", "300ms"} {
		t.Run(hold, func(t *testing.T) {
			g := newHoldRig886(t)
			g.serve(t, holdPrefix886+hold)
			if !g.rt.isPromoted(unmatchedAdaptiveKey) {
				t.Errorf("one %s unmatched run did not promote the unmatched key", hold)
			}
			for _, rq := range [][2]string{{"GET", "/nope"}, {"HEAD", "/nope"}, {"DELETE", "/r"}} {
				if !g.rt.routeAsync(rq[0], rq[1]) {
					t.Errorf("after one %s run: routeAsync(%s %s) = false, want true", hold, rq[0], rq[1])
				}
			}
			if g.rt.routeAsync("GET", "/r") {
				t.Error("routeAsync(GET /r) = true: the matched route was promoted by the unmatched key")
			}
		})
	}
}

// TestRouteKeyKeepsTheTwoMillisecondBar886: a run of 2.5 or 3 ms of a ROUTE's
// chain promotes the route at once, as before; the unmatched key does not
// follow it. A sleep lasts at least its duration, so this holds on any runner.
// It passes on r6 and on the branch alike.
func TestRouteKeyKeepsTheTwoMillisecondBar886(t *testing.T) {
	for _, hold := range []time.Duration{2500 * time.Microsecond, 3 * time.Millisecond} {
		t.Run(hold.String(), func(t *testing.T) {
			g := newHoldRig886(t)
			g.routeHold.Store(int64(hold))
			g.serve(t, "/r")
			if _, ok := g.rt.promoted.Load("/r"); !ok || !g.rt.isPromoted("/r") {
				t.Errorf("one %v run of GET /r did not promote the route (the bar is adaptiveBlockingThreshold, %v)", hold, adaptiveBlockingThreshold)
			}
			if !g.rt.routeAsync("GET", "/r") {
				t.Errorf("routeAsync(GET /r) = false after one %v run", hold)
			}
			if g.rt.isPromoted(unmatchedAdaptiveKey) {
				t.Error("the unmatched key was promoted by a run of a route")
			}
		})
	}
}

// ---- from unmatched_never_settles_886_test.go ----

// celeris#886 (from #852's round-2 review): every request no route matches
// shares one adaptive key (unmatchedAdaptiveKey). Fast unmatched traffic
// (scanner 404s, a healthcheck mounted with Use) used to settle it after
// adaptiveSettleStreak runs; a later unmatched request whose chain blocks
// (pprof, an auth middleware) then ran inline on the engine worker, untimed
// and unpromoted, until the settle re-opener happened to time it. The key
// never settles, so it stays timed and a blocking run promotes it.

// newUnmatchedAdapter886 builds an adapter the way Start does, under the
// AsyncHandlers default with one global middleware that sleeps for the
// duration the request's path names: "/slow" 500us (over
// adaptivePromoteThreshold, under unmatchedImmediateThreshold), "/block" 20 ms
// (over unmatchedImmediateThreshold), anything else not at all.
func newUnmatchedAdapter886(t *testing.T) (*routerAdapter, *router) {
	t.Helper()
	s := New(Config{AsyncHandlers: true})
	s.Use(func(c *Context) error {
		switch c.Path() {
		case "/slow":
			time.Sleep(500 * time.Microsecond)
		case "/block":
			time.Sleep(20 * time.Millisecond)
		}
		return c.Next()
	})
	s.GET("/ping", func(c *Context) error { return c.String(200, "pong") })
	ra := &routerAdapter{server: s}
	ra.buildUnmatchedChains()
	if !s.router.unmatchedAdaptive {
		t.Fatal("the unmatched chain is not adaptive under AsyncHandlers with a global middleware")
	}
	return ra, s.router
}

func serve886(t *testing.T, ra *routerAdapter, method, path string) {
	t.Helper()
	st, _ := newTestStream(method, path)
	if err := ra.HandleStream(context.Background(), st); err != nil {
		t.Fatalf("%s %s: %v", method, path, err)
	}
	st.Release()
}

// TestUnmatchedKeyNeverSettles886: after more fast unmatched runs than
// adaptiveSettleStreak the key is still timed, and the first run that blocks
// promotes it, so routeAsync answers true for every unmatched request.
func TestUnmatchedKeyNeverSettles886(t *testing.T) {
	ra, rt := newUnmatchedAdapter886(t)
	for range 4 * adaptiveSettleStreak {
		serve886(t, ra, "GET", "/nope")
	}
	if _, settled := rt.settled.Load(unmatchedAdaptiveKey); settled {
		t.Fatalf("the unmatched key settled after %d fast runs: a blocking unmatched request would run inline untimed", 4*adaptiveSettleStreak)
	}
	if !rt.adaptiveLearning(unmatchedAdaptiveKey) && !rt.isPromoted(unmatchedAdaptiveKey) {
		t.Fatal("the unmatched key is neither learning nor promoted")
	}
	if rt.isPromoted(unmatchedAdaptiveKey) {
		t.Skip("a fast run took over unmatchedImmediateThreshold on this runner and promoted the key; the settle path was exercised")
	}
	serve886(t, ra, "GET", "/block")
	for _, rq := range [][2]string{{"GET", "/nope"}, {"HEAD", "/nope"}, {"DELETE", "/ping"}, {"OPTIONS", "/ping"}} {
		if !rt.routeAsync(rq[0], rq[1]) {
			t.Errorf("after one blocking run on a key that saw %d fast ones: routeAsync(%s %s) = false, want true", 4*adaptiveSettleStreak, rq[0], rq[1])
		}
	}
	if rt.routeAsync("GET", "/ping") {
		t.Error("routeAsync(GET /ping) = true: the matched route was promoted by the unmatched key")
	}
}

// TestUnmatchedKeySlowStreakPromotes886: the 300 us - 10 ms band, which no
// single run promotes, promotes the unmatched key after adaptivePromoteStreak
// consecutive slow runs, including after a long fast prefix. Pins the slow
// path of recordInlineRun for the unmatched key, which no test of #852 did: a
// mutant that dropped the call passed them all.
func TestUnmatchedKeySlowStreakPromotes886(t *testing.T) {
	ra, rt := newUnmatchedAdapter886(t)
	for range 2 * adaptiveSettleStreak {
		serve886(t, ra, "GET", "/nope")
	}
	if rt.routeAsync("GET", "/nope") {
		t.Skip("a fast run took over unmatchedImmediateThreshold on this runner and promoted the key")
	}
	for range adaptivePromoteStreak {
		if rt.routeAsync("GET", "/nope") {
			break // a slow run took over unmatchedImmediateThreshold: promoted early, as designed
		}
		serve886(t, ra, "GET", "/slow")
	}
	if !rt.routeAsync("GET", "/nope") {
		t.Errorf("after %d consecutive slow (500us) unmatched runs routeAsync(GET /nope) = false, want true", adaptivePromoteStreak)
	}
}

// ---- from unmatched_sync_default_886_test.go ----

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
