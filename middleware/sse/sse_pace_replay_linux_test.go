//go:build linux

package sse_test

import (
	"net"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
)

// TestPaceBrokerReplayWaitsForTheClient: the catch-up of a Broker subscriber that
// reconnects with a Last-Event-ID writes as the live drain does on the native
// engines (celeris#1567): it waits for a client that is behind, so what the engine
// holds for it stays at the pacing bound and not at the replay's size. The store
// holds 20 MiB of events; a client that last saw 0 is caught up while it reads
// nothing: unsent rises past the high mark and stops there. When it starts to
// read it gets every event, once and in order, and then the live one. A catch-up
// that does not wait queues the whole replay in the engine at once.
func TestPaceBrokerReplayWaitsForTheClient(t *testing.T) {
	for _, eng := range paceEngines() {
		t.Run(eng.String(), func(t *testing.T) {
			sse.SetPace(t, 512<<10, 128<<10)
			sse.SetPaceEvery(t, 128<<10)
			const total = 320 // 20 MiB of 64 KiB events
			b := sse.NewBroker(sse.BrokerConfig{SubscriberBuffer: 16, ReplayStore: sse.NewRingBuffer(2 * total)})
			t.Cleanup(b.Close)
			for range total {
				b.Publish(sse.Event{Data: paceBody}) // ids 1 to total, before anyone is subscribed
			}
			cli := make(chan *paceWatch, 1)
			addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: true, WriteTimeout: -1}, func(s *celeris.Server) {
				s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
					w := paceWatchClient(c)
					defer w.stop()
					unsub := b.Subscribe(c)
					defer unsub()
					cli <- w
					<-c.Context().Done()
				}}))
			})
			conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = conn.Close() })
			if _, err := conn.Write([]byte("GET /events HTTP/1.1\r\nHost: " + addr + "\r\nAccept: text/event-stream\r\nLast-Event-ID: 0\r\n\r\n")); err != nil {
				t.Fatal(err)
			}
			var w *paceWatch
			select {
			case w = <-cli:
			case <-time.After(5 * time.Second):
				t.Fatal("the handler did not run")
			}
			bound := paceBrokerBound(paceEvent)
			var maxUnsent int64
			for end := time.Now().Add(500 * time.Millisecond); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
				maxUnsent = max(maxUnsent, w.unsent.Load())
				if maxUnsent > int64(bound) {
					t.Fatalf("unsent reached %d during the catch-up, want at most %d: the catch-up does not wait for the client", maxUnsent, bound)
				}
			}
			if maxUnsent <= int64(sse.PaceHigh()) {
				t.Fatalf("unsent at most %d: the client was not behind, the test did not exercise the wait", maxUnsent)
			}

			res := make(chan paceRead, 1)
			body := paceStuckBody{conn}.read(t)
			go func() { res <- paceParse(body) }()
			for dl := time.Now().Add(30 * time.Second); ; {
				if time.Now().After(dl) {
					t.Fatalf("the end marker never reached the client (unsent %d, the client read %d bytes)", w.unsent.Load(), body.n.Load())
				}
				b.Publish(sse.Event{Event: "end", Data: "end"})
				select {
				case got := <-res:
					if got.err != nil {
						t.Fatalf("the stream failed after %d events: %v", len(got.ids), got.err)
					}
					// The replay 1..total once each and in order, then the first
					// end marker the subscriber received live.
					if len(got.ids) < total+1 {
						t.Fatalf("the client got %d events, want the %d replayed and an end marker", len(got.ids), total)
					}
					paceCheckOrder(t, got.ids[:total], true, total)
					paceCheckOrder(t, got.ids, false, 0)
					t.Logf("replay of %d events (%d MiB), max unsent during it %d KiB (bound %d KiB)", total, total*paceEvent>>20, maxUnsent>>10, bound>>10)
					return
				case <-time.After(50 * time.Millisecond):
				}
			}
		})
	}
}
