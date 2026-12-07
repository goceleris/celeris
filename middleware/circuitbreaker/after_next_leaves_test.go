package circuitbreaker

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// TestBreakerSettlesAResponseThatHasAlreadyLeft: on the Std engine a handler's
// response is on the wire as soon as it is written, and the breaker reads the
// status and settles the request in its window after Next. A 500 written at
// once must still count as a failure and open the breaker, and a success
// written at once must still close a HalfOpen one, by the time the next
// request on the same connection is served.
func TestBreakerSettlesAResponseThatHasAlreadyLeft(t *testing.T) {
	mw, brk := NewWithBreaker(Config{
		Threshold:      0.5,
		MinRequests:    1,
		WindowSize:     time.Minute,
		CooldownPeriod: 150 * time.Millisecond,
		HalfOpenMax:    1,
	})
	var failing atomic.Bool
	failing.Store(true)
	s := celeris.New(celeris.Config{Engine: celeris.Std})
	s.Use(mw)
	s.GET("/work", func(c *celeris.Context) error {
		if failing.Load() {
			return c.String(500, "down")
		}
		return c.String(200, "ok")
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

	// One connection: each request starts after the previous handler chain
	// has returned.
	cl := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{MaxConnsPerHost: 1}}
	get := func() int {
		t.Helper()
		var resp *http.Response
		var err error
		for deadline := time.Now().Add(5 * time.Second); ; {
			resp, err = cl.Get("http://" + ln.Addr().String() + "/work")
			if err == nil || time.Now().After(deadline) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if err != nil {
			t.Fatalf("GET /work: %v", err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	if st := get(); st != 500 {
		t.Fatalf("first request = %d, want the handler's 500", st)
	}
	if st := get(); st != 503 {
		t.Errorf("request after a failure written at once = %d, want 503 (breaker open)", st)
	}
	if got := brk.State(); got != Open {
		t.Errorf("state = %v, want Open", got)
	}

	// Past the cooldown the next request is the probe; it succeeds.
	failing.Store(false)
	time.Sleep(250 * time.Millisecond)
	if st := get(); st != 200 {
		t.Fatalf("probe = %d, want 200", st)
	}
	if st := get(); st != 200 {
		t.Errorf("request after a successful probe = %d, want 200 (breaker closed)", st)
	}
	if got := brk.State(); got != Closed {
		t.Errorf("state = %v, want Closed", got)
	}
}
