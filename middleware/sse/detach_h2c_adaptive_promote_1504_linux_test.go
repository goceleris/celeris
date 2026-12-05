//go:build linux

package sse_test

import (
	"bufio"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// celeris#1504: a handler that calls Context.Detach on an HTTP/2 stream and goes
// on writing runs inline on the event loop thread for the whole stream: an
// HTTP/2 stream has no engine detach hook, so nothing hands it to a goroutine.
// Its timed run lasts the whole stream, so it is a blocking run and one stream
// promotes the adaptive route (Config.AsyncHandlers, no .Async()), as it does
// for any handler that holds the loop. A detach that left the loop (a native
// HTTP/1 stream) only feeds the consecutive-run streak; this one must not be
// given that exemption, or each of the first eight such streams would hold the
// event loop for its whole length.
//
// The handler is the user's own, not the SSE middleware: an SSE stream over
// HTTP/2 on a native engine is refused (a 500) by the guard of celeris#1506
// before it runs, so it cannot show this.
//
// The signal is when the response headers reach the client. An inline stream's
// headers go out when the handler returns, after the whole stream; a promoted
// route's go out while the handler runs, from the worker pool.

const h2cDetachStream1504 = 200 * time.Millisecond

// detachAndWrite1504 writes the headers, detaches, and keeps writing for
// h2cDetachStream1504, sleeping between the writes (it holds its thread).
func detachAndWrite1504(c *celeris.Context) error {
	sw := c.StreamWriter()
	if err := sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}}); err != nil {
		return err
	}
	done := c.Detach()
	defer done()
	for end := time.Now().Add(h2cDetachStream1504); time.Now().Before(end); {
		if _, err := sw.Write([]byte("tick\n")); err != nil {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
	return sw.Close()
}

func TestDetachOnH2CStreamPromotesTheAdaptiveRouteOnTheFirstStream1504(t *testing.T) {
	addr, shutdown := startSSEServerCfg(t, celeris.Config{
		Engine:          celeris.Epoll,
		Workers:         2,
		AsyncHandlers:   true,
		ShutdownTimeout: 2 * time.Second,
	}, false, detachAndWrite1504)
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
		if head > h2cDetachStream1504/2 {
			t.Fatalf("stream %d: headers after %v, want them while the handler runs (it holds %v): "+
				"one inline stream of %v must promote the route", n, head.Round(time.Millisecond),
				h2cDetachStream1504, h2cDetachStream1504)
		}
	}
}
