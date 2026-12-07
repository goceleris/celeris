package overload

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/observe"
)

// TestOverloadAccountsForAResponseThatHasAlreadyLeft: on the Std engine a
// handler's response is on the wire as soon as it is written, while the
// handler may still be running. The in-flight count must cover the whole
// handler (still 1 when the client holds the response of a handler that is
// working on), must be given back by the time the next request on the same
// connection is served (a leaked count would reject it at Reject: 1), and the
// latency EMA, taken after Next, must include the work done after the write.
func TestOverloadAccountsForAResponseThatHasAlreadyLeft(t *testing.T) {
	mw, ctrl := NewWithController(Config{
		CollectorProvider: func() *observe.Collector { return nil },
		DepthThresholds:   DepthThresholds{Reject: 1},
	})
	defer ctrl.Stop()

	const tail = 120 * time.Millisecond
	var seenInFlight atomic.Int32
	s := celeris.New(celeris.Config{Engine: celeris.Std})
	s.Use(mw)
	s.GET("/slow", func(c *celeris.Context) error {
		if err := c.String(200, "ok"); err != nil {
			return err
		}
		time.Sleep(tail) // work after the response has left
		return nil
	})
	s.GET("/probe", func(c *celeris.Context) error {
		seenInFlight.Store(ctrl.InFlight())
		return c.String(200, "probe")
	})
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
	get := func(path string) int {
		t.Helper()
		var resp *http.Response
		var err error
		for deadline := time.Now().Add(5 * time.Second); ; {
			resp, err = cl.Get("http://" + ln.Addr().String() + path)
			if err == nil || time.Now().After(deadline) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	start := time.Now()
	if st := get("/slow"); st != 200 {
		t.Fatalf("GET /slow = %d, want 200", st)
	}
	if time.Since(start) >= tail {
		t.Skip("response was held until the handler returned; the probe below does not apply")
	}
	if n := ctrl.InFlight(); n != 1 {
		t.Errorf("InFlight = %d with the handler still running after its response left, want 1", n)
	}
	// Same connection: served only after the handler above has returned.
	if st := get("/probe"); st != 200 {
		t.Fatalf("GET /probe = %d, want 200 (the first request's in-flight count must be given back)", st)
	}
	if n := seenInFlight.Load(); n != 1 {
		t.Errorf("InFlight inside /probe = %d, want 1", n)
	}
	// The EMA has blended the fast probe in; it still has to carry most of
	// the slow handler's work.
	if ema := ctrl.LatencyEMA(); ema < tail/2 {
		t.Errorf("LatencyEMA = %v, want at least %v (the handler's work after its write)", ema, tail/2)
	}
}
