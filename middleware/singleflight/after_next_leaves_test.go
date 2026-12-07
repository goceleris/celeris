package singleflight

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

func startAfterNextServer(t *testing.T, setup func(s *celeris.Server)) string {
	t.Helper()
	s := celeris.New(celeris.Config{Engine: celeris.Std})
	setup(s)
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
	return "http://" + ln.Addr().String()
}

// TestSingleflightLeaderAndWaiterBothHaveResponse: the leader's handler writes
// its response at once (c.String); a waiter that joined while it ran gets the
// same response with the x-singleflight marker already among its headers, the
// leader gets its own, and the handler ran once.
func TestSingleflightLeaderAndWaiterBothHaveResponse(t *testing.T) {
	joined := make(chan struct{}, 4)
	prev := testHookWaiterJoined
	testHookWaiterJoined = func() { joined <- struct{}{} }
	t.Cleanup(func() { testHookWaiterJoined = prev })

	var ran atomic.Int32
	entered := make(chan struct{}, 1)
	gate := make(chan struct{})
	base := startAfterNextServer(t, func(s *celeris.Server) {
		s.Use(New())
		s.GET("/v", func(c *celeris.Context) error {
			ran.Add(1)
			entered <- struct{}{}
			<-gate
			return c.String(200, "ok")
		})
	})
	type result struct {
		code   int
		body   string
		marker string
		err    error
	}
	get := func(out *result, wg *sync.WaitGroup) {
		defer wg.Done()
		resp, err := http.Get(base + "/v")
		if err != nil {
			out.err = err
			return
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		out.code, out.body, out.marker = resp.StatusCode, string(b), resp.Header.Get("X-Singleflight")
	}
	var leader, waiter result
	var wg sync.WaitGroup
	wg.Add(1)
	go get(&leader, &wg)
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		close(gate)
		t.Fatal("the leader's handler did not start")
	}
	wg.Add(1)
	go get(&waiter, &wg)
	select {
	case <-joined:
	case <-time.After(10 * time.Second):
		close(gate)
		t.Fatal("the second request did not join the call")
	}
	close(gate)
	wg.Wait()
	for name, r := range map[string]result{"leader": leader, "waiter": waiter} {
		if r.err != nil {
			t.Fatalf("%s: %v", name, r.err)
		}
		if r.code != 200 || r.body != "ok" {
			t.Errorf("%s: %d %q, want 200 \"ok\"", name, r.code, r.body)
		}
	}
	if waiter.marker != "HIT" {
		t.Errorf("waiter x-singleflight %q, want HIT", waiter.marker)
	}
	if n := ran.Load(); n != 1 {
		t.Errorf("handler ran %d times, want 1", n)
	}
}
