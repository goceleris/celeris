//go:build linux

package cache_test

import (
	"context"
	"io"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/cache"
	"github.com/goceleris/celeris/middleware/store"
)

type hitAnswer struct {
	status int
	body   string
	link   []string
	err    error
}

// hitClient sends GETs on one connection, with a timeout: a request that gets
// no response is an error, not a hang.
func hitClient(t *testing.T, addr string) func(path string) hitAnswer {
	t.Helper()
	tr := &http.Transport{MaxConnsPerHost: 1}
	t.Cleanup(tr.CloseIdleConnections)
	cl := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	return func(path string) hitAnswer {
		resp, err := cl.Get("http://" + addr + path)
		if err != nil {
			return hitAnswer{err: err}
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		return hitAnswer{resp.StatusCode, string(b), resp.Header.Values("Link"), err}
	}
}

func storeAll(int) bool { return true }

// TestHitAnswersAsTheMissWasAnswered pins a hit giving what the miss's client
// got, when StatusFilter admits the status: a status outside 100 to 999 is a
// 500 with the body, a header sent twice is sent twice.
func TestHitAnswersAsTheMissWasAnswered(t *testing.T) {
	cases := []struct {
		name   string
		h      celeris.HandlerFunc
		status int
		body   string
		link   []string
	}{
		{"string-0", func(c *celeris.Context) error { return c.String(0, "x") }, 500, "x", nil},
		{"string-0-empty", func(c *celeris.Context) error { return c.String(0, "") }, 500, "", nil},
		{"blob-0", func(c *celeris.Context) error { return c.Blob(0, "", []byte("data")) }, 500, "data", nil},
		{"nocontent-0", func(c *celeris.Context) error { return c.NoContent(0) }, 500, "", nil},
		{"two-links", func(c *celeris.Context) error {
			c.AddHeader("link", "</a>")
			c.AddHeader("link", "</b>")
			return c.String(200, "ok")
		}, 200, "ok", []string{"</a>", "</b>"}},
		{"nothing", func(*celeris.Context) error { return nil }, 200, "", nil},
	}
	for _, a := range mw719Arms(t) {
		t.Run(a.name, func(t *testing.T) {
			var runs atomic.Int32
			addr, stop := mw719Start(t, func() *celeris.Server {
				srv := celeris.New(celeris.Config{Engine: a.engine, AsyncHandlers: a.async})
				srv.Use(cache.New(cache.Config{StatusFilter: storeAll}))
				for _, tc := range cases {
					srv.GET("/"+tc.name, func(c *celeris.Context) error { runs.Add(1); return tc.h(c) })
				}
				return srv
			})
			defer stop()
			get := hitClient(t, addr)
			for _, tc := range cases {
				before := runs.Load()
				for i, what := range []string{"miss", "hit"} {
					got := get("/" + tc.name)
					if got.err != nil || got.status != tc.status || got.body != tc.body || !slices.Equal(got.link, tc.link) {
						t.Errorf("%s %s (request %d): %d %q link=%q err=%v, want %d %q %q", tc.name, what, i+1, got.status, got.body, got.link, got.err, tc.status, tc.body, tc.link)
					}
				}
				if got := runs.Load() - before; got != 1 {
					t.Errorf("%s: the handler ran %d times, want 1", tc.name, got)
				}
			}
		})
	}
}

// TestCacheUnderPreAnswersEveryRequest pins cache as pre-routing middleware
// with a StatusFilter that admits everything: it never holds the route's
// response, so it stores nothing, and every request is answered by the route.
func TestCacheUnderPreAnswersEveryRequest(t *testing.T) {
	for _, a := range mw719Arms(t) {
		t.Run(a.name, func(t *testing.T) {
			addr, stop := mw719Start(t, func() *celeris.Server {
				srv := celeris.New(celeris.Config{Engine: a.engine, AsyncHandlers: a.async})
				srv.Pre(cache.New(cache.Config{StatusFilter: storeAll}))
				srv.GET("/x", func(c *celeris.Context) error { return c.String(201, "made") })
				return srv
			})
			defer stop()
			get := hitClient(t, addr)
			for i := range 3 {
				if got := get("/x"); got.err != nil || got.status != 201 || got.body != "made" {
					t.Fatalf("request %d: %d %q err=%v, want 201 made", i+1, got.status, got.body, got.err)
				}
			}
		})
	}
}

// TestHitOfAnOldEntryWithStatusZero pins the hit of an entry an earlier
// version stored with status 0 and a body: the response was written, so it is
// not an empty 200.
func TestHitOfAnOldEntryWithStatusZero(t *testing.T) {
	for _, a := range mw719Arms(t) {
		t.Run(a.name, func(t *testing.T) {
			kv := store.NewMemoryKV()
			old := store.EncodedResponse{Headers: [][2]string{{"content-type", "text/plain"}}, Body: []byte("x")}
			if err := kv.Set(context.Background(), "k", old.Encode(), time.Minute); err != nil {
				t.Fatal(err)
			}
			addr, stop := mw719Start(t, func() *celeris.Server {
				srv := celeris.New(celeris.Config{Engine: a.engine, AsyncHandlers: a.async})
				srv.Use(cache.New(cache.Config{Store: kv, KeyGenerator: func(*celeris.Context) string { return "k" }}))
				srv.GET("/x", func(c *celeris.Context) error { return c.String(201, "ran") })
				return srv
			})
			defer stop()
			if got := hitClient(t, addr)("/x"); got.err != nil || got.status != 500 || got.body != "x" {
				t.Errorf("%d %q err=%v, want 500 x", got.status, got.body, got.err)
			}
		})
	}
}
