//go:build linux

package sse_test

import (
	"bufio"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
)

// celeris#1504: an SSE stream over h2c on an adaptive route (Config.AsyncHandlers,
// no .Async()) runs inline on the event loop for its whole life: an HTTP/2 stream
// has no engine detach hook, so the middleware runs the stream in the handler. Its
// timed run lasts the whole stream, so it is a blocking run and one stream promotes
// the route, as it does for any handler that holds the loop. A detach that left the
// loop (a native HTTP/1 stream) only feeds the consecutive-run streak; this one must
// not be given that exemption, or each of the first eight streams would hold the
// event loop for its whole length.
//
// The signal is when the response headers reach the client. An inline stream's
// headers go out when the handler returns, after the whole stream; a promoted
// route's go out at once, while the handler runs.

const h2cAdaptiveStream1504 = 200 * time.Millisecond

func TestSSEOverH2CPromotesTheAdaptiveRouteOnTheFirstStream1504(t *testing.T) {
	h := sse.New(sse.Config{
		HeartbeatInterval: -1,
		Handler: func(c *sse.Client) {
			if c.Send(sse.Event{Data: "tick"}) != nil {
				return
			}
			select {
			case <-c.Context().Done():
			case <-time.After(h2cAdaptiveStream1504):
			}
		},
	})
	addr, shutdown := startSSEServerCfg(t, celeris.Config{
		Engine:          celeris.Epoll,
		Workers:         2,
		AsyncHandlers:   true,
		ShutdownTimeout: 2 * time.Second,
	}, false, h)
	defer shutdown()
	tr := h2cClient889(addr)
	defer tr.CloseIdleConnections()

	// stream returns the time the response headers took, and reads the body to
	// its end.
	stream := func(n int) time.Duration {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+addr+"/events", nil)
		req.Header.Set("Accept", "text/event-stream")
		began := time.Now()
		resp, err := tr.RoundTrip(req)
		if err != nil {
			t.Fatalf("stream %d: %v", n, err)
		}
		head := time.Since(began)
		defer func() { _ = resp.Body.Close() }()
		if resp.ProtoMajor != 2 || resp.StatusCode != 200 {
			t.Fatalf("stream %d: proto %s status %d, want HTTP/2 200", n, resp.Proto, resp.StatusCode)
		}
		br := bufio.NewReader(resp.Body)
		for {
			if _, err := br.ReadString('\n'); err != nil {
				break
			}
		}
		return head
	}

	first := stream(1) // inline: the route is still learning
	t.Logf("stream 1: headers after %v", first.Round(time.Millisecond))
	for n := 2; n <= 3; n++ {
		head := stream(n)
		t.Logf("stream %d: headers after %v", n, head.Round(time.Millisecond))
		if head > h2cAdaptiveStream1504/2 {
			t.Fatalf("stream %d: headers after %v, want them while the handler runs (it holds %v): "+
				"one inline stream of %v must promote the route", n, head.Round(time.Millisecond),
				h2cAdaptiveStream1504, h2cAdaptiveStream1504)
		}
	}
}
