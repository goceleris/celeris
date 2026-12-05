package celeris

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// The rows of the StreamWriter.WaitDrain table that do not need a native
// engine: std (HTTP/1.1) and HTTP/2 (driven in memory through conn.ProcessH2,
// as the late-writer tests are). The native HTTP/1.1 rows are in
// stream_waitdrain_linux_test.go.

// wdStart starts a server on a free port and returns its address; it is shut
// down when the test ends.
func wdStart(t *testing.T, cfg Config, register func(*Server)) (string, *Server) {
	t.Helper()
	cfg.Addr = "127.0.0.1:0"
	s := New(cfg)
	register(s)
	failed := make(chan error, 1)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := s.StartWithContext(ctx); err != nil {
			failed <- err
		}
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Error("the server did not stop")
		}
	})
	for range 1000 {
		select {
		case err := <-failed:
			t.Fatalf("start %v: %v", cfg.Engine, err)
		default:
		}
		if a := s.Addr(); a != nil {
			if c, err := net.DialTimeout("tcp", a.String(), time.Second); err == nil {
				_ = c.Close()
				return a.String(), s
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("start %v: no listener", cfg.Engine)
	return "", nil
}

// wdProbe is what a handler saw of Unsent and WaitDrain.
type wdProbe struct {
	unsent  int
	err     error
	elapsed time.Duration
}

func wdProbeOf(ctx context.Context, sw *StreamWriter) wdProbe {
	u := sw.Unsent()
	start := time.Now()
	err := sw.WaitDrain(ctx, 0)
	return wdProbe{unsent: u, err: err, elapsed: time.Since(start)}
}

// Std row: Write blocks in the kernel, so nothing is unsent, and WaitDrain
// returns nil at once whatever ctx says.
func TestWaitDrainStdRow(t *testing.T) {
	res := make(chan [2]wdProbe, 1)
	addr, _ := wdStart(t, Config{Engine: Std}, func(s *Server) {
		s.GET("/x", func(c *Context) error {
			sw := c.StreamWriter()
			if err := sw.WriteHeader(200, nil); err != nil {
				return err
			}
			if _, err := sw.Write(bytes.Repeat([]byte("x"), 256<<10)); err != nil {
				return err
			}
			cancelled, cancel := context.WithCancel(context.Background())
			cancel()
			res <- [2]wdProbe{wdProbeOf(context.Background(), sw), wdProbeOf(cancelled, sw)}
			return sw.Close()
		})
	})
	resp, err := http.Get("http://" + addr + "/x")
	if err != nil {
		t.Fatal(err)
	}
	n, _ := io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if n != 256<<10 {
		t.Fatalf("body %d bytes, want %d", n, 256<<10)
	}
	for i, p := range <-res {
		if p.unsent != 0 || p.err != nil || p.elapsed > 100*time.Millisecond {
			t.Errorf("std probe %d: Unsent=%d WaitDrain=%v after %v, want 0, nil, at once", i, p.unsent, p.err, p.elapsed)
		}
	}
}

// The std row over HTTP/2 (h2c, prior knowledge): the same answers, the writer
// being net/http's.
func TestWaitDrainStdHTTP2Row(t *testing.T) {
	res := make(chan wdProbe, 1)
	addr, _ := wdStart(t, Config{Engine: Std}, func(s *Server) {
		s.GET("/x", func(c *Context) error {
			sw := c.StreamWriter()
			if err := sw.WriteHeader(200, nil); err != nil {
				return err
			}
			if _, err := sw.Write(bytes.Repeat([]byte("x"), 256<<10)); err != nil {
				return err
			}
			res <- wdProbeOf(context.Background(), sw)
			return sw.Close()
		})
	})
	cl := &http.Client{Timeout: 20 * time.Second, Transport: &http2.Transport{
		AllowHTTP: true,
		DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, addr)
		},
	}}
	resp, err := cl.Get("http://" + addr + "/x")
	if err != nil {
		t.Fatal(err)
	}
	n, _ := io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.ProtoMajor != 2 || n != 256<<10 {
		t.Fatalf("proto %d, body %d bytes, want HTTP/2 and %d", resp.ProtoMajor, n, 256<<10)
	}
	if p := <-res; p.unsent != 0 || p.err != nil || p.elapsed > 100*time.Millisecond {
		t.Errorf("std h2: Unsent=%d WaitDrain=%v after %v, want 0, nil, at once", p.unsent, p.err, p.elapsed)
	}
}

// A StreamWriter of a writer that keeps no queue (a test recorder) answers 0
// and nil, as std does.
func TestWaitDrainWriterWithoutQueue(t *testing.T) {
	sw := &StreamWriter{}
	if u := sw.Unsent(); u != 0 {
		t.Errorf("Unsent = %d, want 0", u)
	}
	if err := sw.WaitDrain(context.Background(), 0); err != nil {
		t.Errorf("WaitDrain = %v, want nil", err)
	}
}

// h2Rows: what Unsent and WaitDrain say on HTTP/2 for a route marked Async
// (a worker-pool goroutine, whose Write waits for the peer's window itself), a
// route that is not (the handler is inline, and what the window refuses is
// buffered on the stream), and a stream whose handler has returned.
func TestWaitDrainHTTP2Rows(t *testing.T) {
	const window = 65535 // the peer's initial window, stream and connection
	t.Run("async route", func(t *testing.T) {
		got := make(chan wdProbe, 1)
		srv := New(Config{})
		srv.GET("/x", func(c *Context) error {
			sw := c.StreamWriter()
			if err := sw.WriteHeader(200, nil); err != nil {
				return err
			}
			if _, err := sw.Write(make([]byte, 1000)); err != nil { // inside the window
				return err
			}
			got <- wdProbeOf(context.Background(), sw)
			return sw.Close()
		}).Async()
		newLateH2(t, srv, "/x")
		p := <-got
		if p.unsent != 0 || p.err != nil || p.elapsed > 100*time.Millisecond {
			t.Errorf("async h2: Unsent=%d WaitDrain=%v after %v, want 0, nil, at once", p.unsent, p.err, p.elapsed)
		}
	})
	t.Run("route that is not async", func(t *testing.T) {
		got := make(chan wdProbe, 1)
		srv := New(Config{})
		srv.GET("/x", func(c *Context) error {
			sw := c.StreamWriter()
			if err := sw.WriteHeader(200, nil); err != nil {
				return err
			}
			if _, err := sw.Write(make([]byte, window+30000)); err != nil { // the window takes 65535, the stream buffers the rest
				return err
			}
			got <- wdProbeOf(context.Background(), sw)
			return nil
		})
		newLateH2(t, srv, "/x")
		p := <-got
		if p.unsent != 30000 {
			t.Errorf("inline h2: Unsent = %d, want the 30000 bytes the window refused", p.unsent)
		}
		if !errors.Is(p.err, ErrWaitOnLoop) || p.elapsed > 100*time.Millisecond {
			t.Errorf("inline h2: WaitDrain = %v after %v, want ErrWaitOnLoop at once", p.err, p.elapsed)
		}
	})
	t.Run("after the handler returned", func(t *testing.T) {
		ch := make(chan *StreamWriter, 1)
		srv := New(Config{})
		srv.GET("/x", func(c *Context) error {
			sw := c.StreamWriter()
			if err := sw.WriteHeader(200, nil); err != nil {
				return err
			}
			ch <- sw
			return nil
		})
		newLateH2(t, srv, "/x")
		sw := <-ch
		if u := sw.Unsent(); u != 0 {
			t.Errorf("Unsent after the stream ended = %d, want 0", u)
		}
		start := time.Now()
		if err := sw.WaitDrain(context.Background(), 0); !errors.Is(err, stream.ErrStreamEnded) || time.Since(start) > 100*time.Millisecond {
			t.Errorf("WaitDrain after the stream ended = %v after %v, want ErrStreamEnded at once", err, time.Since(start))
		}
	})
	t.Run("a StreamWriter of a Context detached after its stream ended", func(t *testing.T) {
		sw := &StreamWriter{refused: stream.ErrStreamEnded}
		if u := sw.Unsent(); u != 0 {
			t.Errorf("Unsent = %d, want 0", u)
		}
		if err := sw.WaitDrain(context.Background(), 0); !errors.Is(err, stream.ErrStreamEnded) {
			t.Errorf("WaitDrain = %v, want ErrStreamEnded", err)
		}
	})
}
