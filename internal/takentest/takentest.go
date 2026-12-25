// Package takentest holds the checks that the buffering middleware and timeout
// share for a request that was detached or taken over below them.
package takentest

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// Variant is one middleware configuration to check.
type Variant struct {
	Name string
	// New builds a fresh middleware.
	New func() celeris.HandlerFunc
	// Outlive is how long a hijacking handler runs after it has answered.
	Outlive time.Duration
	// Unbuffered marks a middleware that holds no response back, so an answer
	// goes out before the handler detaches.
	Unbuffered bool
}

// NotFlushed checks that a request detached or taken over below a middleware,
// with nothing buffered, is not its to flush: it returns the chain's own error
// and nothing else. FlushResponse's ErrResponseWritten marked such a detached
// request failed, and a stream that done() was to end was cut.
func NotFlushed(t *testing.T, method string, variants ...Variant) {
	t.Helper()
	engines := []struct {
		name string
		e    celeris.EngineType
	}{{"std", celeris.Std}}
	if runtime.GOOS == "linux" {
		engines = append(engines, struct {
			name string
			e    celeris.EngineType
		}{"epoll", celeris.Epoll})
	}
	errTaken := errors.New("the handler's own error")
	// stream drops the buffer the middleware asked for, detaches, and ends the
	// response by done() alone.
	stream := func(c *celeris.Context) error {
		c.DiscardBufferedResponse()
		sw := c.StreamWriter()
		if sw == nil {
			return errors.New("no StreamWriter")
		}
		done := c.Detach()
		work := func() {
			defer done()
			if err := sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}}); err != nil {
				return
			}
			for range 3 {
				if _, err := sw.Write([]byte("chunk;")); err != nil {
					return
				}
				_ = sw.Flush()
				time.Sleep(50 * time.Millisecond)
			}
		}
		if c.EngineSupportsAsyncDetach() {
			go work()
		} else {
			work()
		}
		return nil
	}
	// hijack takes the connection over, answers on it and returns ret.
	hijack := func(ret error, after time.Duration) celeris.HandlerFunc {
		return func(c *celeris.Context) error {
			conn, err := c.Hijack()
			if err != nil {
				return err
			}
			_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 18\r\nConnection: close\r\n\r\nchunk;chunk;chunk;"))
			_ = conn.Close()
			time.Sleep(after)
			return ret
		}
	}
	for _, v := range variants {
		for _, rc := range []struct {
			name string
			h    celeris.HandlerFunc
			want error
		}{
			{"detached stream ended by done", stream, nil},
			{"hijacked", hijack(nil, v.Outlive), nil},
			{"hijacked, handler error", hijack(errTaken, v.Outlive), errTaken},
		} {
			for _, eng := range engines {
				t.Run(v.Name+"/"+rc.name+"/"+eng.name, func(t *testing.T) {
					got := make(chan error, 1)
					s := celeris.New(celeris.Config{Addr: "127.0.0.1:0", Engine: eng.e, ShutdownTimeout: time.Second})
					s.Use(func(c *celeris.Context) error {
						err := c.Next()
						got <- err
						return err
					}, v.New())
					s.Handle(method, "/r", rc.h)
					startErr := make(chan error, 1)
					go func() { startErr <- s.Start() }()
					t.Cleanup(func() {
						ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
						defer cancel()
						_ = s.Shutdown(ctx)
						<-startErr
					})
					for deadline := time.Now().Add(5 * time.Second); s.Addr() == nil; time.Sleep(5 * time.Millisecond) {
						if time.Now().After(deadline) {
							t.Fatal("server did not start")
						}
					}
					conn, err := net.DialTimeout("tcp", s.Addr().String(), 5*time.Second)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = conn.Close() }()
					_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
					req := method + " /r HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\nIdempotency-Key: k1\r\nContent-Length: 0\r\n\r\n"
					if _, err := conn.Write([]byte(req)); err != nil {
						t.Fatal(err)
					}
					resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
					if err != nil {
						t.Fatal(err)
					}
					// A response that lacks its last chunk reads as
					// io.ErrUnexpectedEOF.
					body, err := io.ReadAll(resp.Body)
					if resp.StatusCode != 200 || err != nil || strings.Count(string(body), "chunk;") != 3 {
						t.Errorf("response: status %d, body %q, read error %v; want 200, 3 chunks, whole", resp.StatusCode, body, err)
					}
					select {
					case err := <-got:
						if err != rc.want {
							t.Errorf("middleware returned %v, want %v", err, rc.want)
						}
					case <-time.After(5 * time.Second):
						t.Error("the chain did not return")
					}
				})
			}
		}
	}
}

// StillReported checks that with something buffered the middleware keeps what
// it did: a handler that
// answered and then detached has a response nobody can send any more, the flush
// is refused, the client gets 500 and Server.OnError is told.
func StillReported(t *testing.T, method string, variants ...Variant) {
	t.Helper()
	engines := []struct {
		name string
		e    celeris.EngineType
	}{{"std", celeris.Std}}
	if runtime.GOOS == "linux" {
		engines = append(engines, struct {
			name string
			e    celeris.EngineType
		}{"epoll", celeris.Epoll})
	}
	for _, v := range variants {
		for _, eng := range engines {
			t.Run(v.Name+"/"+eng.name, func(t *testing.T) {
				got := make(chan error, 1)
				told := make(chan error, 1)
				s := celeris.New(celeris.Config{Addr: "127.0.0.1:0", Engine: eng.e, ShutdownTimeout: time.Second})
				s.Use(func(c *celeris.Context) error {
					err := c.Next()
					got <- err
					return err
				}, v.New())
				s.OnError(func(_ *celeris.Context, err error) { told <- err })
				s.Handle(method, "/r", func(c *celeris.Context) error {
					if err := c.String(202, "queued"); err != nil {
						return err
					}
					done := c.Detach()
					go func() {
						time.Sleep(50 * time.Millisecond)
						done()
					}()
					return nil
				})
				startErr := make(chan error, 1)
				go func() { startErr <- s.Start() }()
				t.Cleanup(func() {
					ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
					defer cancel()
					_ = s.Shutdown(ctx)
					<-startErr
				})
				for deadline := time.Now().Add(5 * time.Second); s.Addr() == nil; time.Sleep(5 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatal("server did not start")
					}
				}
				conn, err := net.DialTimeout("tcp", s.Addr().String(), 5*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				req := method + " /r HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\nIdempotency-Key: k1\r\nContent-Length: 0\r\n\r\n"
				if _, err := conn.Write([]byte(req)); err != nil {
					t.Fatal(err)
				}
				resp, err := http.ReadResponse(bufio.NewReader(conn), &http.Request{Method: method})
				if err != nil {
					t.Fatal(err)
				}
				body, err := io.ReadAll(resp.Body)
				if err != nil {
					t.Fatal(err)
				}
				wantStatus := 500
				if v.Unbuffered {
					wantStatus = 202
				}
				if resp.StatusCode != wantStatus {
					t.Errorf("status %d, body %q, want %d", resp.StatusCode, body, wantStatus)
				}
				select {
				case err := <-got:
					if v.Unbuffered && err != nil {
						t.Errorf("middleware returned %v, want nil", err)
					}
					if !v.Unbuffered && !errors.Is(err, celeris.ErrDetached) {
						t.Errorf("middleware returned %v, want celeris.ErrDetached", err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the chain did not return")
				}
				if !v.Unbuffered {
					select {
					case err := <-told:
						if !errors.Is(err, celeris.ErrDetached) {
							t.Errorf("OnError got %v, want celeris.ErrDetached", err)
						}
					case <-time.After(5 * time.Second):
						t.Error("OnError was not told")
					}
				}
			})
		}
	}
}
