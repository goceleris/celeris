//go:build linux

package idempotency_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/idempotency"
	"github.com/goceleris/celeris/middleware/store"
)

// wholeAnswer is a response as it arrived: the status, the header lines but
// Date (lowercased names, sorted) and the body.
type wholeAnswer struct {
	status int
	header []string
	body   string
}

func whole(conn net.Conn, br *bufio.Reader, method, path, key string) (wholeAnswer, error) {
	var a wholeAnswer
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	req := method + " " + path + " HTTP/1.1\r\nHost: h\r\n"
	if key != "" {
		req += "Idempotency-Key: " + key + "\r\n"
	}
	if method == "POST" {
		req += "Content-Length: 0\r\n"
	}
	if _, err := io.WriteString(conn, req+"\r\n"); err != nil {
		return a, err
	}
	line, err := br.ReadString('\n')
	if err != nil {
		return a, err
	}
	if f := strings.Fields(line); len(f) > 1 {
		a.status, _ = strconv.Atoi(f[1])
	}
	n, chunked := 0, false
	for {
		l, err := br.ReadString('\n')
		if err != nil {
			return a, err
		}
		if l == "\r\n" {
			break
		}
		k, v, _ := strings.Cut(strings.TrimRight(l, "\r\n"), ":")
		k, v = strings.ToLower(k), strings.TrimSpace(v)
		if k == "content-length" {
			n, _ = strconv.Atoi(v)
		}
		// net/http sends a response with no body and no length chunked.
		chunked = chunked || k == "transfer-encoding" && v == "chunked"
		if k != "date" {
			a.header = append(a.header, k+": "+v)
		}
	}
	slices.Sort(a.header)
	if chunked {
		// Only the empty chunked body: the last chunk and no trailer.
		end := make([]byte, len("0\r\n\r\n"))
		if _, err := io.ReadFull(br, end); err != nil || string(end) != "0\r\n\r\n" {
			return a, fmt.Errorf("chunked body %q: %v", end, err)
		}
		return a, nil
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(br, body); err != nil {
		return a, err
	}
	a.body = string(body)
	return a, nil
}

// TestReplayAnswersAsTheFirstRequestWasAnswered pins a replay giving what the
// first request's client got: status, headers and body, for a status outside
// 100 to 999 (500 with the body), for a header sent more than once, and for a
// handler that wrote nothing (the server's empty 200).
func TestReplayAnswersAsTheFirstRequestWasAnswered(t *testing.T) {
	cases := []struct {
		name   string
		h      celeris.HandlerFunc
		status int
		body   string
	}{
		{"string-0", func(c *celeris.Context) error { return c.String(0, "x") }, 500, "x"},
		{"string-0-empty", func(c *celeris.Context) error { return c.String(0, "") }, 500, ""},
		{"blob-0", func(c *celeris.Context) error { return c.Blob(0, "", []byte("data")) }, 500, "data"},
		{"nocontent-0", func(c *celeris.Context) error { return c.NoContent(0) }, 500, ""},
		{"nocontent-65536", func(c *celeris.Context) error { return c.NoContent(65536) }, 500, ""},
		{"string-65736", func(c *celeris.Context) error { return c.String(65736, "y") }, 500, "y"},
		{"two-cookies", func(c *celeris.Context) error {
			c.AddHeader("set-cookie", "a=1")
			c.AddHeader("set-cookie", "b=2")
			return c.String(201, "made")
		}, 201, "made"},
		{"nothing", func(*celeris.Context) error { return nil }, 200, ""},
	}
	for _, a := range mw719Arms(t) {
		t.Run(a.name, func(t *testing.T) {
			var runs atomic.Int32
			addr, stop := mw719Start(t, func() *celeris.Server {
				srv := celeris.New(celeris.Config{Engine: a.engine, AsyncHandlers: a.async})
				srv.Use(idempotency.New())
				for _, tc := range cases {
					srv.POST("/"+tc.name, func(c *celeris.Context) error { runs.Add(1); return tc.h(c) })
				}
				srv.GET("/next", func(c *celeris.Context) error { return c.String(200, "next") })
				return srv
			})
			defer stop()

			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					conn, br := mw719Dial(t, addr)
					defer func() { _ = conn.Close() }()
					before := runs.Load()
					first, err := whole(conn, br, "POST", "/"+tc.name, "key-"+tc.name)
					if err != nil || first.status != tc.status || first.body != tc.body {
						t.Errorf("first request: %d %q err=%v, want %d %q", first.status, first.body, err, tc.status, tc.body)
					}
					again, err := whole(conn, br, "POST", "/"+tc.name, "key-"+tc.name)
					if err != nil {
						t.Fatalf("replay: %v", err)
					}
					if again.status != tc.status || again.body != tc.body {
						t.Errorf("replay: %d %q, want %d %q", again.status, again.body, tc.status, tc.body)
					}
					// net/http and the native engines differ in what they add
					// to an empty 200 nothing wrote (celeris#1788).
					if tc.name != "nothing" && !slices.Equal(again.header, first.header) {
						t.Errorf("replay headers %q, the first request's %q", again.header, first.header)
					}
					if got := runs.Load() - before; got != 1 {
						t.Errorf("the handler ran %d times, want 1", got)
					}
					if n, err := whole(conn, br, "GET", "/next", ""); err != nil || n.body != "next" {
						t.Errorf("next request on the connection: %d %q err=%v", n.status, n.body, err)
					}
				})
			}
		})
	}
}

// TestReplayOfAnOldEntry pins the replay of entries an earlier version stored
// with status 0: one with a body was a response that was written, and is not
// an empty 200 now; one with neither a type nor a body is taken for a handler
// that wrote nothing.
func TestReplayOfAnOldEntry(t *testing.T) {
	cases := []struct {
		name   string
		rep    store.EncodedResponse
		status int
		body   string
	}{
		{"typed-body", store.EncodedResponse{Headers: [][2]string{{"content-type", "text/plain"}}, Body: []byte("x")}, 500, "x"},
		{"untyped-body", store.EncodedResponse{Headers: [][2]string{{"content-type", ""}}, Body: []byte("data")}, 500, "data"},
		{"nothing", store.EncodedResponse{}, 200, ""},
	}
	for _, a := range mw719Arms(t) {
		t.Run(a.name, func(t *testing.T) {
			kv := idempotency.NewMemoryStore()
			for _, tc := range cases {
				// 2 is the completed-entry marker.
				if err := kv.Set(context.Background(), "key-"+tc.name, append([]byte{2}, tc.rep.Encode()...), time.Minute); err != nil {
					t.Fatal(err)
				}
			}
			addr, stop := mw719Start(t, func() *celeris.Server {
				srv := celeris.New(celeris.Config{Engine: a.engine, AsyncHandlers: a.async})
				srv.Use(idempotency.New(idempotency.Config{Store: kv}))
				srv.POST("/x", func(c *celeris.Context) error { return c.String(299, "ran") })
				return srv
			})
			defer stop()
			for _, tc := range cases {
				conn, br := mw719Dial(t, addr)
				got, err := whole(conn, br, "POST", "/x", "key-"+tc.name)
				_ = conn.Close()
				if err != nil || got.status != tc.status || got.body != tc.body {
					t.Errorf("%s: %d %q err=%v, want %d %q", tc.name, got.status, got.body, err, tc.status, tc.body)
				}
			}
		})
	}
}

// TestRetryUnderPreIsAnswered pins idempotency as pre-routing middleware: the
// route's handler runs after it has returned, so it never holds the response.
// A retry is answered 409, without running the handler again, and the
// connection goes on serving.
func TestRetryUnderPreIsAnswered(t *testing.T) {
	for _, a := range mw719Arms(t) {
		t.Run(a.name, func(t *testing.T) {
			var runs, fails atomic.Int32
			addr, stop := mw719Start(t, func() *celeris.Server {
				srv := celeris.New(celeris.Config{Engine: a.engine, AsyncHandlers: a.async})
				srv.Pre(idempotency.New())
				srv.POST("/pay", func(c *celeris.Context) error { runs.Add(1); return c.String(201, "paid") })
				srv.POST("/fail", func(*celeris.Context) error { fails.Add(1); return errors.New("failed") })
				srv.GET("/next", func(c *celeris.Context) error { return c.String(200, "next") })
				return srv
			})
			defer stop()
			conn, br := mw719Dial(t, addr)
			defer func() { _ = conn.Close() }()
			if got, err := whole(conn, br, "POST", "/pay", "key-pre"); err != nil || got.status != 201 || got.body != "paid" {
				t.Fatalf("first request: %d %q err=%v, want 201 paid", got.status, got.body, err)
			}
			if got, err := whole(conn, br, "POST", "/pay", "key-pre"); err != nil || got.status != 409 {
				t.Fatalf("retry: %d %q err=%v, want 409", got.status, got.body, err)
			}
			if n, err := whole(conn, br, "GET", "/next", ""); err != nil || n.body != "next" {
				t.Errorf("next request on the connection: %d %q err=%v", n.status, n.body, err)
			}
			// A first request that failed: the retry gets the same answer,
			// and the handler does not run again.
			if got, err := whole(conn, br, "POST", "/fail", "key-fail"); err != nil || got.status != 500 {
				t.Fatalf("failing request: %d %q err=%v, want 500", got.status, got.body, err)
			}
			if got, err := whole(conn, br, "POST", "/fail", "key-fail"); err != nil || got.status != 409 {
				t.Fatalf("retry of the failed request: %d %q err=%v, want 409", got.status, got.body, err)
			}
			if fails.Load() != 1 {
				t.Errorf("the failing handler ran %d times, want 1", fails.Load())
			}
			if runs.Load() != 1 {
				t.Errorf("the handler ran %d times, want 1", runs.Load())
			}
		})
	}
}
