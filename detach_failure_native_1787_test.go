package celeris

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/conn"
)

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
