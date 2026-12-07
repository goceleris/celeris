package adapters_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/adapters"
)

// TestWrapMiddlewareHeadersReachAResponseThatHasAlreadyLeft: on the Std engine
// the handler's response is on the wire as soon as it is written. A header the
// stdlib middleware sets before it calls the inner handler (what the godoc
// promises) must be on that response, and the stdlib middleware's own code
// after next.ServeHTTP must have run by the time the next request on the same
// connection is served. A header set after next.ServeHTTP is too late for a
// response that has left, as it is for net/http itself when the handler has
// written the body; it is not asserted.
func TestWrapMiddlewareHeadersReachAResponseThatHasAlreadyLeft(t *testing.T) {
	var afterNext atomic.Int32
	mw := adapters.WrapMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Before", "yes")
			next.ServeHTTP(w, r)
			afterNext.Add(1)
		})
	})
	s := celeris.New(celeris.Config{Engine: celeris.Std})
	s.Use(mw)
	s.GET("/ok", func(c *celeris.Context) error { return c.String(200, "ok") })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("server did not stop within 10s")
		}
	}()

	cl := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxConnsPerHost: 1}}
	get := func() (*http.Response, string) {
		t.Helper()
		var resp *http.Response
		var err error
		for deadline := time.Now().Add(5 * time.Second); ; {
			resp, err = cl.Get("http://" + ln.Addr().String() + "/ok")
			if err == nil || time.Now().After(deadline) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("GET /ok: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		return resp, string(b)
	}

	resp, body := get()
	if resp.StatusCode != 200 || body != "ok" {
		t.Fatalf("GET /ok = %d %q", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Before"); got != "yes" {
		t.Errorf("X-Before on the response the client received = %q, want yes", got)
	}
	get() // the first handler chain has returned once this is served
	if n := afterNext.Load(); n < 1 {
		t.Errorf("the stdlib middleware's code after next.ServeHTTP ran %d times before the next request, want at least 1", n)
	}
}
