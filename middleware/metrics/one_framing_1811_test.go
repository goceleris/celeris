package metrics_test

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/metrics"
)

// failingCollector makes Registry.Gather fail: it describes nothing and sends a
// metric that cannot be written.
type failingCollector struct{}

func (failingCollector) Describe(chan<- *prometheus.Desc) {}
func (failingCollector) Collect(ch chan<- prometheus.Metric) {
	ch <- prometheus.NewInvalidMetric(prometheus.NewDesc("broken", "h", nil, nil), io.ErrUnexpectedEOF)
}

// celeris#1811: the answers the middleware writes for an error carry one
// Content-Type and the length of their own body, not the length set for another
// response. Which type that is stays as it was: this module builds against a
// published celeris, which gives it no way to ask whether a Context can still be
// answered before it touches the headers.
func TestRefusalsSendOneTypeAndTheirOwnLength1811(t *testing.T) {
	const declaredType = "application/problem+json"
	broken := prometheus.NewRegistry()
	broken.MustRegister(failingCollector{})
	for _, tc := range []struct {
		name   string
		cfg    metrics.Config
		status int
		body   string
	}{
		{"denied", metrics.Config{AuthFunc: func(*celeris.Context) bool { return false }}, 403, ""},
		{"gather", metrics.Config{Registry: broken}, 500, "internal error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := celeris.New(celeris.Config{
				Engine: celeris.Std, Protocol: celeris.HTTP1, Addr: "127.0.0.1:0", ShutdownTimeout: 2 * time.Second,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			s.Use(func(c *celeris.Context) error {
				c.SetHeader("Content-Type", declaredType)
				c.SetHeader("Content-Length", "100000")
				return c.Next()
			})
			s.GET("/metrics", func(*celeris.Context) error { return nil }).Use(metrics.New(tc.cfg))
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- s.StartWithContext(ctx) }()
			t.Cleanup(func() { cancel(); <-done })
			for range 600 {
				if s.Addr() != nil {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			conn, err := net.Dial("tcp", s.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
			if _, err := io.WriteString(conn, "GET /metrics HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			res, err := http.ReadResponse(bufio.NewReader(conn), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = res.Body.Close() }()
			body, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatalf("status %d, body %d bytes: %v", res.StatusCode, len(body), err)
			}
			if res.StatusCode != tc.status || string(body) != tc.body {
				t.Errorf("%d %q, want %d %q", res.StatusCode, body, tc.status, tc.body)
			}
			if got := res.Header.Values("Content-Type"); len(got) != 1 {
				t.Errorf("Content-Type %q, want one line", got)
			}
			if res.ContentLength != int64(len(tc.body)) {
				t.Errorf("Content-Length %d, want %d", res.ContentLength, len(tc.body))
			}
		})
	}
}

// A middleware that detaches and calls Next: the answer is refused, and the
// headers, which the detached goroutine owns, are left as they were.
func TestRefusalsLeaveADetachedContextsHeaders1811(t *testing.T) {
	broken := prometheus.NewRegistry()
	broken.MustRegister(failingCollector{})
	for _, tc := range []struct {
		name string
		cfg  metrics.Config
	}{
		{"denied", metrics.Config{AuthFunc: func(*celeris.Context) bool { return false }}},
		{"gather", metrics.Config{Registry: broken}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			seen := make(chan [][2]string, 1)
			s := celeris.New(celeris.Config{
				Engine: celeris.Std, Protocol: celeris.HTTP1, Addr: "127.0.0.1:0", ShutdownTimeout: 2 * time.Second,
				Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
			})
			s.Use(func(c *celeris.Context) error {
				c.SetHeader("Content-Type", "text/csv")
				done := c.Detach()
				over := make(chan struct{})
				go func() {
					defer done()
					<-over
					seen <- slices.Clone(c.ResponseHeaders())
				}()
				defer close(over)
				return c.Next()
			})
			s.GET("/metrics", func(*celeris.Context) error { return nil }).Use(metrics.New(tc.cfg))
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- s.StartWithContext(ctx) }()
			t.Cleanup(func() { cancel(); <-done })
			for range 600 {
				if s.Addr() != nil {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			conn, err := net.Dial("tcp", s.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if _, err := io.WriteString(conn, "GET /metrics HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			select {
			case headers := <-seen:
				if !slices.Contains(headers, [2]string{"content-type", "text/csv"}) {
					t.Errorf("the goroutine's headers %q lost its content-type", headers)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the request did not reach the goroutine")
			}
		})
	}
}

// The same while the goroutine is at work on the headers. Repeated, for the
// race detector.
func TestRefusalDoesNotRaceADetachedGoroutine1811(t *testing.T) {
	seen := make(chan struct{}, 1)
	s := celeris.New(celeris.Config{
		Engine: celeris.Std, Protocol: celeris.HTTP1, Addr: "127.0.0.1:0", ShutdownTimeout: 2 * time.Second,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	s.Use(func(c *celeris.Context) error {
		c.SetHeader("Content-Type", "text/csv")
		done := c.Detach()
		started := make(chan struct{})
		go func() {
			defer done()
			close(started)
			for range 200 {
				c.SetHeader("x-g", "1")
				_ = c.ResponseHeaders()
			}
			seen <- struct{}{}
		}()
		<-started
		return c.Next()
	})
	s.GET("/metrics", func(*celeris.Context) error { return nil }).
		Use(metrics.New(metrics.Config{AuthFunc: func(*celeris.Context) bool { return false }}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithContext(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	for range 600 {
		if s.Addr() != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	for range 40 {
		conn, err := net.Dial("tcp", s.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(conn, "GET /metrics HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-seen:
			_ = conn.Close()
		case <-time.After(5 * time.Second):
			_ = conn.Close()
			t.Fatal("the request did not reach the goroutine")
		}
	}
}
