package celeris_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// celeris#1615: under ToHandler a handler that Detaches is served as on the
// router. ServeHTTP waits for done, the goroutine writes the response through
// its StreamWriter, and the Context is released (OnRelease, back to the pool)
// only after done.

// The goroutine writes the whole response after the handler returned.
func TestToHandlerDetachedGoroutineWritesTheResponse1615(t *testing.T) {
	srv := httptest.NewServer(celeris.ToHandler(func(c *celeris.Context) error {
		done := c.Detach()
		sw := c.StreamWriter()
		if sw == nil {
			return fmt.Errorf("StreamWriter is nil under ToHandler")
		}
		go func() {
			defer done()
			time.Sleep(50 * time.Millisecond)
			_ = sw.WriteHeader(201, [][2]string{{"content-type", "text/plain"}, {"x-from", "goroutine"}})
			_, _ = sw.Write([]byte("part-1;"))
			_ = sw.Flush()
			time.Sleep(20 * time.Millisecond)
			_, _ = sw.Write([]byte("part-2"))
			_ = sw.Close()
		}()
		return nil
	}))
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 201 || resp.Header.Get("x-from") != "goroutine" || string(body) != "part-1;part-2" {
		t.Fatalf("got %d x-from=%q %q; want 201, goroutine, \"part-1;part-2\"", resp.StatusCode, resp.Header.Get("x-from"), body)
	}
}

// Detached Contexts of concurrent requests are released only after their
// done, and until then each goroutine reads its own request (under -race:
// nobody else is handed the Context).
func TestToHandlerReleasesADetachedContextOnlyAfterDone1615(t *testing.T) {
	type report struct {
		want, got     string
		releasedEarly bool
	}
	reports := make(chan report, 64)
	srv := httptest.NewServer(celeris.ToHandler(func(c *celeris.Context) error {
		want := strings.Clone(c.Header("x-id"))
		var doneCalled atomic.Bool
		c.OnRelease(func() {
			if !doneCalled.Load() {
				reports <- report{want: want, releasedEarly: true}
			}
		})
		done := c.Detach()
		sw := c.StreamWriter()
		go func() {
			time.Sleep(100 * time.Millisecond)
			got := strings.Clone(c.Header("x-id"))
			c.Set("seen", got)
			v, _ := c.Get("seen")
			reports <- report{want: want, got: fmt.Sprint(v)}
			_ = sw.WriteHeader(200, nil)
			_, _ = sw.Write([]byte(got))
			doneCalled.Store(true)
			done()
		}()
		return nil
	}))
	defer srv.Close()
	const n = 16
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() {
			id := fmt.Sprintf("id-%02d", i)
			req, _ := http.NewRequest(http.MethodGet, srv.URL, nil)
			req.Header.Set("x-id", id)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Error(err)
				return
			}
			defer func() { _ = resp.Body.Close() }()
			if b, _ := io.ReadAll(resp.Body); string(b) != id {
				t.Errorf("%s: body %q", id, b)
			}
		})
	}
	wg.Wait()
	for range n {
		r := <-reports
		if r.releasedEarly {
			t.Errorf("%s: the Context was released before done", r.want)
		} else if r.got != r.want {
			t.Errorf("a detached goroutine read %q, its request was %q", r.got, r.want)
		}
	}
}

// A request whose context ends while ServeHTTP waits for done ends the wait as
// on the router: Context() is cancelled and a SetWSDetachClose function runs;
// the goroutine that watches either calls done, and ServeHTTP returns then. It
// does not return before done.
func TestToHandlerCancelledRequestEndsTheWaitAsOnTheRouter1615(t *testing.T) {
	for _, watch := range []string{"Context", "SetWSDetachClose"} {
		t.Run(watch, func(t *testing.T) {
			started := make(chan struct{})
			returned := make(chan struct{})
			var doneCalled atomic.Bool
			h := celeris.ToHandler(func(c *celeris.Context) error {
				done := c.Detach()
				finish := func() { doneCalled.Store(true); done() }
				if watch == "Context" {
					ctx := c.Context()
					go func() { <-ctx.Done(); finish() }()
				} else {
					c.SetWSDetachClose(finish)
				}
				sw := c.StreamWriter()
				_ = sw.WriteHeader(200, nil)
				_ = sw.Flush()
				close(started)
				return nil
			})
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer close(returned)
				h.ServeHTTP(w, r)
			}))
			defer srv.Close()
			ctx, cancel := context.WithCancel(context.Background())
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
			go func() {
				if resp, err := http.DefaultClient.Do(req); err == nil {
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
				}
			}()
			<-started
			select {
			case <-returned:
				t.Fatal("ServeHTTP returned before done was called")
			case <-time.After(150 * time.Millisecond):
			}
			cancel()
			select {
			case <-returned:
			case <-time.After(5 * time.Second):
				t.Fatal("ServeHTTP did not return within 5 s of the request's cancel")
			}
			if !doneCalled.Load() {
				t.Fatal("ServeHTTP returned without done")
			}
		})
	}
}
