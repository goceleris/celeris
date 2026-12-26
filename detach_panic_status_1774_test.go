package celeris

import (
	"context"
	"testing"
	"time"

	"github.com/goceleris/celeris/observe"
)

// TestDetachThenPanicRecordsTheTakersStatus1774 pins celeris#1774: a handler
// that Detaches, hands done() to a goroutine and then panics. handlePanic wrote
// c.statusCode = 500 on the handler goroutine while the done func Detach
// returned read c.statusCode on the goroutine, for the metrics snapshot: a data
// race, and a status that depended on which ran first. A detached request's
// response is its taker's (celeris#852), so the status the collector records is
// the taker's snapshot, the status set before the panic.
//
// done is called well after the panic, so on the unfixed code the write has
// happened and the read follows it with no ordering between them: -race reports
// it, and without -race the recorded status is the 500 the panic wrote.
func TestDetachThenPanicRecordsTheTakersStatus1774(t *testing.T) {
	cases := []struct {
		name       string
		status     int
		wantErrors uint64 // 5xx responses the collector counts
	}{
		{"taker 200", 200, 0},
		{"taker 404", 404, 0},
		{"taker 503", 503, 1}, // control: a 5xx taker snapshot is still counted
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := New(Config{})
			got := make(chan int, 1)
			srv.GET("/d", func(c *Context) error {
				// OnRelease runs in the release goroutine, after done() closed
				// detachDone: it reads the snapshot the collector's status comes
				// from, in the order the metrics goroutine reads it.
				c.OnRelease(func() {
					if snap := c.detachSnap; snap != nil {
						got <- snap.status
					} else {
						got <- -1
					}
				})
				c.Status(tc.status)
				done := c.Detach()
				go func() {
					time.Sleep(100 * time.Millisecond)
					done()
				}()
				panic("panic after Detach")
			})
			adapter := &routerAdapter{server: srv}
			s, _ := newTestStream("GET", "/d")
			defer s.Release()
			if err := adapter.HandleStream(context.Background(), s); err != nil {
				t.Fatalf("HandleStream: %v", err)
			}
			snap := waitRecorded1774(t, srv, 1)
			select {
			case st := <-got:
				if st != tc.status {
					t.Errorf("the taker's snapshot holds status %d, want %d (handlePanic's 500 must not replace it)", st, tc.status)
				}
			case <-time.After(5 * time.Second):
				t.Error("the Context was not released")
			}
			if snap.ErrorsTotal != tc.wantErrors {
				t.Errorf("collector counted %d 5xx for a taker status of %d, want %d: "+
					"handlePanic's 500 must not reach a detached request's metrics",
					snap.ErrorsTotal, tc.status, tc.wantErrors)
			}
		})
	}
}

// TestPanicWithoutDetachStillRecords500x1774 is the control: a request that
// panics and did not Detach is recorded with the 500 handlePanic writes.
func TestPanicWithoutDetachStillRecords500x1774(t *testing.T) {
	srv := New(Config{})
	srv.GET("/p", func(c *Context) error {
		c.Status(200)
		panic("panic without Detach")
	})
	adapter := &routerAdapter{server: srv}
	s, _ := newTestStream("GET", "/p")
	defer s.Release()
	if err := adapter.HandleStream(context.Background(), s); err != nil {
		t.Fatalf("HandleStream: %v", err)
	}
	snap := waitRecorded1774(t, srv, 1)
	if snap.ErrorsTotal != 1 {
		t.Errorf("collector counted %d 5xx for a panic without Detach, want 1", snap.ErrorsTotal)
	}
}

func waitRecorded1774(t *testing.T, srv *Server, want uint64) observe.Snapshot {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		// The collector counts a request before its error, and its latency
		// bucket last: once the buckets hold want, a snapshot taken after that
		// has the errors too.
		snap := srv.Collector().Snapshot()
		var recorded uint64
		for _, n := range snap.LatencyBuckets {
			recorded += n
		}
		if recorded >= want {
			return srv.Collector().Snapshot()
		}
		if time.Now().After(deadline) {
			t.Fatalf("the request was not recorded within 5 s (requests=%d)", snap.RequestsTotal)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
