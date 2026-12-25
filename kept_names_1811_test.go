package celeris

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/goceleris/celeris/internal/conn"
)

// The native HTTP/1 writer takes a list of two headers that ends in
// content-length for a writer's own content-type and content-length, and reads
// the first one's value without its name (celeris#1811). No builder of a
// response with no body may hand it a list of the handler's that looks so: the
// header keeps its name.
func TestHandlerHeaderKeepsItsName1811(t *testing.T) {
	const v = "text/plain" // a value the writer knows by heart
	srv := New(Config{Engine: IOUring, AsyncHandlers: false})
	one := func(c *Context) { c.SetHeader("x-a", v) }
	two := func(c *Context) { one(c); c.SetHeader("content-length", "5") }
	handle := func(path string, h HandlerFunc) {
		srv.GET(path, h)
		srv.HEAD(path, h)
	}
	handle("/nocontent", func(c *Context) error { two(c); return c.NoContent(200) })
	handle("/nocontent404", func(c *Context) error { two(c); return c.NoContent(404) })
	handle("/nocontent304", func(c *Context) error { two(c); return c.NoContent(304) })
	handle("/buffered", func(c *Context) error {
		c.BufferResponse()
		two(c)
		if err := c.NoContent(202); err != nil {
			return err
		}
		return c.FlushResponse()
	})
	handle("/redirect", func(c *Context) error {
		c.SetHeader("location", "/first")
		c.SetHeader("content-length", "5")
		return c.Redirect(302, v)
	})
	handle("/silent", func(c *Context) error { one(c); return nil })
	handle("/silentlen", func(c *Context) error { two(c); return nil })
	handle("/closed", func(c *Context) error { one(c); return c.StreamWriter().Close() })
	handle("/flushed", func(c *Context) error { one(c); return c.StreamWriter().Flush() })
	// A closing response loses its Connection fields before the writer looks
	// at the shape of the list, so the header must be safe without them.
	handle("/closing-silent", func(c *Context) error { one(c); c.SetHeader("connection", "close"); return nil })
	handle("/closing-first", func(c *Context) error { c.SetHeader("connection", "close"); two(c); return c.NoContent(200) })
	handle("/closing-middle", func(c *Context) error {
		one(c)
		c.SetHeader("connection", "close")
		c.SetHeader("content-length", "5")
		return c.NoContent(404)
	})
	srv.POST("/only-post", func(*Context) error { return nil })
	adapter := &routerAdapter{server: srv}

	answer := func(method, path string) []string {
		var out bytes.Buffer
		state := conn.NewH1State()
		req := method + " " + path + " HTTP/1.1\r\nHost: x\r\n\r\n"
		// A response that says Connection: close ends the connection, which
		// ProcessH1 reports as an error once it has written it.
		if err := conn.ProcessH1(context.Background(), []byte(req), state, adapter, func(b []byte) { out.Write(b) }); err != nil && !strings.HasPrefix(path, "/closing") {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		conn.CloseH1(state)
		head, _, _ := strings.Cut(out.String(), "\r\n\r\n")
		return strings.Split(head, "\r\n")
	}

	for _, path := range []string{"/nocontent", "/nocontent404", "/nocontent304", "/buffered", "/redirect", "/silent", "/silentlen", "/closed", "/flushed", "/closing-silent", "/closing-first", "/closing-middle"} {
		for _, method := range []string{"GET", "HEAD"} {
			lines := answer(method, path)
			name := "x-a"
			if path == "/redirect" {
				name = "location"
			}
			if !slices.Contains(lines, name+": "+v) {
				t.Errorf("%s %s: no %q line, got %q", method, path, name+": "+v, lines)
			}
			// One content-length line, none on a chunked answer; a 304 may
			// have either count.
			want := 1
			if slices.Contains(lines, "transfer-encoding: chunked") {
				want = 0
			}
			if n := len(slices.DeleteFunc(slices.Clone(lines), func(l string) bool { return !strings.HasPrefix(l, "content-length:") })); n != want && !strings.Contains(lines[0], "304") {
				t.Errorf("%s %s: %d content-length lines, want %d: %q", method, path, n, want, lines)
			}
			for _, l := range lines {
				if strings.HasPrefix(l, "content-type:") {
					t.Errorf("%s %s: a content-type the handler never set: %q", method, path, lines)
				}
			}
		}
	}
}

// TestOptionsAnswerKeepsItsOrder1811: the automatic OPTIONS answer has a
// header the writer reads by name already, and is sent as it was.
func TestOptionsAnswerKeepsItsOrder1811(t *testing.T) {
	srv := New(Config{Engine: IOUring, AsyncHandlers: false})
	srv.POST("/only-post", func(*Context) error { return nil })
	var out bytes.Buffer
	state := conn.NewH1State()
	if err := conn.ProcessH1(context.Background(), []byte("OPTIONS /only-post HTTP/1.1\r\nHost: x\r\n\r\n"), state, &routerAdapter{server: srv}, func(b []byte) { out.Write(b) }); err != nil {
		t.Fatal(err)
	}
	conn.CloseH1(state)
	if got := out.String(); !strings.Contains(got, "\r\nallow: POST, OPTIONS\r\ncontent-length: 0\r\n") {
		t.Errorf("the OPTIONS answer changed: %q", got)
	}
}

// TestEmptyStreamHeadIsTheWires1811: a StreamWriter that only closed or
// flushed is answered with no body, and whether the declared length stays is
// decided by the request on the wire, not by a method a middleware set.
func TestEmptyStreamHeadIsTheWires1811(t *testing.T) {
	srv := New(Config{Engine: IOUring, AsyncHandlers: false})
	srv.Pre(func(c *Context) error {
		if c.Path() == "/get-as-head" {
			c.SetMethod("HEAD")
		} else if c.Path() == "/head-as-get" {
			c.SetMethod("GET")
		}
		return c.Next()
	})
	h := func(c *Context) error {
		c.SetHeader("content-length", "100000")
		return c.StreamWriter().Close()
	}
	for _, p := range []string{"/get-as-head", "/head-as-get"} {
		srv.GET(p, h)
		srv.HEAD(p, h)
	}
	adapter := &routerAdapter{server: srv}
	for _, tc := range []struct{ method, path, want string }{
		{"GET", "/get-as-head", "content-length: 0"},
		{"HEAD", "/head-as-get", "content-length: 100000"},
	} {
		var out bytes.Buffer
		state := conn.NewH1State()
		req := tc.method + " " + tc.path + " HTTP/1.1\r\nHost: x\r\n\r\n"
		if err := conn.ProcessH1(context.Background(), []byte(req), state, adapter, func(b []byte) { out.Write(b) }); err != nil {
			t.Fatalf("%s: %v", tc.path, err)
		}
		conn.CloseH1(state)
		if !strings.Contains(out.String(), "\r\n"+tc.want+"\r\n") {
			t.Errorf("%s %s: want %q, got %q", tc.method, tc.path, tc.want, out.String())
		}
	}
}
