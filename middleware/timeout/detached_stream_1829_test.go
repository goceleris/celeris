package timeout_test

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/probe"
	"github.com/goceleris/celeris/middleware/sse"
	"github.com/goceleris/celeris/middleware/timeout"
	"github.com/goceleris/celeris/middleware/websocket"
)

func detachedEngines() []celeris.EngineType {
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll)
		if p := probe.Probe(); p.IOUringTier >= celerisengine.High && p.ProvidedBuffers {
			engines = append(engines, celeris.IOUring, celeris.Adaptive)
		}
	}
	return engines
}

// detachedServer starts a server with the middleware and routes mk installs.
func detachedServer(t *testing.T, eng celeris.EngineType, mk func(s *celeris.Server)) string {
	t.Helper()
	s := celeris.New(celeris.Config{Addr: "127.0.0.1:0", Engine: eng, ShutdownTimeout: time.Second})
	mk(s)
	startErr := make(chan error, 1)
	go func() { startErr <- s.Start() }()
	for deadline := time.Now().Add(5 * time.Second); s.Addr() == nil; time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-startErr:
			t.Fatalf("start: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not start")
		}
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
		<-startErr
	})
	return s.Addr().String()
}

// detachedDo sends one request and returns the response with its whole body. A
// body that lacks its last chunk is an error.
func detachedDo(t *testing.T, addr, path, accept string) (int, string, error) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: x\r\nAccept: "+accept+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		return 0, "", err
	}
	body, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(body), err
}

func detachedRecorder(got chan error) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		err := c.Next()
		got <- err
		return err
	}
}

// An SSE stream behind a global timeout runs until the timeout's deadline, on
// every engine. On the native engines the handler returns at once and the
// stream goes on in a goroutine: releasing the context then ended it at once.
func TestSSEBehindTimeoutRunsToTheDeadline(t *testing.T) {
	const limit = 2 * time.Second
	for _, eng := range detachedEngines() {
		for _, async := range []bool{false, true} {
			name := eng.String()
			if async {
				name += "/async"
			}
			t.Run(name, func(t *testing.T) {
				ended := make(chan error, 1)
				got := make(chan error, 1)
				addr := detachedServer(t, eng, func(s *celeris.Server) {
					s.Use(detachedRecorder(got), timeout.New(timeout.Config{Timeout: limit}))
					r := s.GET("/sse", sse.New(sse.Config{Handler: func(cl *sse.Client) {
						tick := time.NewTicker(100 * time.Millisecond)
						defer tick.Stop()
						// A safety net: a stream the timeout does not end.
						giveUp := time.After(3 * limit)
						for {
							select {
							case <-cl.Context().Done():
								ended <- cl.Context().Err()
								return
							case <-giveUp:
								ended <- errors.New("the stream outlived the timeout")
								return
							case <-tick.C:
								if err := cl.SendData("tick"); err != nil {
									ended <- cl.Context().Err()
									return
								}
							}
						}
					}}))
					if async {
						r.Async()
					}
				})
				start := time.Now()
				status, body, err := detachedDo(t, addr, "/sse", "text/event-stream")
				took := time.Since(start)
				if status != 200 || err != nil {
					t.Fatalf("status %d, read error %v, want a whole 200", status, err)
				}
				if n := strings.Count(body, "data: tick"); n < 10 {
					t.Errorf("%d events, want one each 100 ms for %v", n, limit)
				}
				if took < limit-200*time.Millisecond || took > limit+2*time.Second {
					t.Errorf("the stream ran %v, want about %v", took, limit)
				}
				select {
				case err := <-ended:
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("the client context ended with %v, want context.DeadlineExceeded", err)
					}
				case <-time.After(5 * time.Second):
					t.Error("the handler did not return")
				}
				select {
				case err := <-got:
					if err != nil {
						t.Errorf("timeout returned %v for a detached request, want nil", err)
					}
				case <-time.After(5 * time.Second):
					t.Error("the chain did not return")
				}
			})
		}
	}
}

// The middleware writes nothing to a Context a goroutine owns, and leaves its
// request context alive. Run with -race: the goroutine reads the context while
// the middleware returns.
func TestDetachedRequestKeepsItsContext(t *testing.T) { detachedKeepsItsContext(t, false) }

func TestDetachedRequestKeepsItsContextPreemptive(t *testing.T) { detachedKeepsItsContext(t, true) }

func detachedKeepsItsContext(t *testing.T, preemptive bool) {
	for _, eng := range detachedEngines() {
		t.Run(eng.String(), func(t *testing.T) {
			returned := make(chan struct{}, 1)
			seen := make(chan error, 1)
			addr := detachedServer(t, eng, func(s *celeris.Server) {
				s.Use(func(c *celeris.Context) error {
					err := c.Next()
					returned <- struct{}{}
					return err
				}, timeout.New(timeout.Config{Timeout: 20 * time.Second, Preemptive: preemptive}))
				s.GET("/own", func(c *celeris.Context) error {
					if preemptive {
						// Preemptive mode buffers: no writer until the
						// buffer is given up.
						c.DiscardBufferedResponse()
					}
					sw := c.StreamWriter()
					done := c.Detach()
					respond := func() {
						_ = sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}})
						_, _ = sw.Write([]byte("ok"))
						_ = sw.Close()
					}
					if !c.EngineSupportsAsyncDetach() {
						// std: the handler's return ends the response.
						defer done()
						respond()
						seen <- nil
						return nil
					}
					// done() releases the Context: not before it was read.
					read := make(chan struct{})
					go func() {
						defer done()
						// Alongside the middleware's return.
						for range 50 {
							_ = c.Context().Err()
							_, _ = c.Context().Deadline()
							time.Sleep(time.Millisecond)
						}
						<-read
						respond()
					}()
					go func() {
						defer close(read)
						<-returned
						ctx := c.Context()
						if _, ok := ctx.Deadline(); !ok {
							seen <- errors.New("the request context has no deadline: the middleware restored it")
							return
						}
						select {
						case <-ctx.Done():
							seen <- ctx.Err()
						default:
							seen <- nil
						}
					}()
					return nil
				})
			})
			status, body, err := detachedDo(t, addr, "/own", "*/*")
			if status != 200 || body != "ok" || err != nil {
				t.Fatalf("status %d, body %q, error %v", status, body, err)
			}
			select {
			case err := <-seen:
				if err != nil {
					t.Errorf("after the middleware returned: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("no report from the handler")
			}
		})
	}
}

// Something buffered and the request detached: the middleware keeps what it
// did, and reads its deadline without racing a goroutine that arms the timer.
func TestDetachedWithABufferedAnswer(t *testing.T) {
	for _, eng := range detachedEngines() {
		t.Run(eng.String(), func(t *testing.T) {
			addr := detachedServer(t, eng, func(s *celeris.Server) {
				s.Use(func(c *celeris.Context) error {
					c.BufferResponse()
					err := c.Next()
					if ferr := c.FlushResponse(); ferr != nil && err == nil {
						err = ferr
					}
					return err
				}, timeout.New(timeout.Config{Timeout: 20 * time.Second}))
				s.GET("/r", func(c *celeris.Context) error {
					if err := c.String(202, "queued"); err != nil {
						return err
					}
					done := c.Detach()
					ctx := c.Context()
					go func() {
						defer done()
						_ = ctx.Done()
						time.Sleep(20 * time.Millisecond)
					}()
					return nil
				})
			})
			for range 20 {
				if status, _, err := detachedDo(t, addr, "/r", "*/*"); status != 500 || err != nil {
					t.Fatalf("status %d, error %v, want 500", status, err)
				}
			}
		})
	}
}

// A handler that detaches and then panics: the context is the goroutine's.
func TestDetachThenPanicKeepsTheContext(t *testing.T) {
	for _, eng := range detachedEngines() {
		t.Run(eng.String(), func(t *testing.T) {
			seen := make(chan error, 1)
			addr := detachedServer(t, eng, func(s *celeris.Server) {
				s.Use(func(c *celeris.Context) (err error) {
					defer func() {
						if recover() == nil {
							return
						}
						ctx := c.Context()
						if _, ok := ctx.Deadline(); !ok {
							seen <- errors.New("no deadline: the middleware restored the context")
							return
						}
						seen <- ctx.Err()
					}()
					return c.Next()
				}, timeout.New(timeout.Config{Timeout: 20 * time.Second}))
				s.GET("/r", func(c *celeris.Context) error {
					done := c.Detach()
					_ = c.Context().Done() // arm the timer
					go func() {
						time.Sleep(50 * time.Millisecond)
						done()
					}()
					panic("after Detach")
				})
			})
			conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			if _, err := io.WriteString(conn, "GET /r HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-seen:
				if err != nil {
					t.Errorf("request context after the panic: %v, want alive", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the panic did not arrive")
			}
		})
	}
}

// A request that is not detached gets its context back, as before.
func TestAttachedRequestContextIsRestored(t *testing.T) {
	for _, eng := range detachedEngines() {
		t.Run(eng.String(), func(t *testing.T) {
			seen := make(chan bool, 1)
			addr := detachedServer(t, eng, func(s *celeris.Server) {
				s.Use(func(c *celeris.Context) error {
					before := c.Context()
					err := c.Next()
					seen <- c.Context() == before
					return err
				}, timeout.New(timeout.Config{Timeout: 20 * time.Second}))
				s.GET("/r", func(c *celeris.Context) error { return c.String(200, "ok") })
			})
			if status, body, err := detachedDo(t, addr, "/r", "*/*"); status != 200 || body != "ok" || err != nil {
				t.Fatalf("status %d, body %q, error %v", status, body, err)
			}
			if !<-seen {
				t.Error("the request context was not restored")
			}
		})
	}
}

// A WebSocket that outlives the timeout: its context ends at the deadline and
// not before, the connection goes on, and the middleware reports no error.
func TestWebSocketOutlivesTheTimeout(t *testing.T) { webSocketOutlivesTheTimeout(t, false) }

func TestWebSocketOutlivesTheTimeoutPreemptive(t *testing.T) { webSocketOutlivesTheTimeout(t, true) }

func webSocketOutlivesTheTimeout(t *testing.T, preemptive bool) {
	const limit = time.Second
	for _, eng := range detachedEngines() {
		t.Run(eng.String(), func(t *testing.T) {
			atStart := make(chan error, 1)
			got := make(chan error, 1)
			addr := detachedServer(t, eng, func(s *celeris.Server) {
				s.Use(detachedRecorder(got), timeout.New(timeout.Config{Timeout: limit, Preemptive: preemptive}))
				s.GET("/ws", websocket.New(websocket.Config{Handler: func(ws *websocket.Conn) {
					first := true
					for {
						mt, msg, err := ws.ReadMessage()
						if err != nil {
							return
						}
						if first {
							first = false
							// Long after the upgrade handler returned, well
							// before the deadline.
							time.Sleep(100 * time.Millisecond)
							atStart <- ws.Context().Err()
						}
						if err := ws.WriteMessage(mt, msg); err != nil {
							return
						}
					}
				}}))
			})
			conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
			br := bufio.NewReader(conn)
			if _, err := io.WriteString(conn, "GET /ws HTTP/1.1\r\nHost: x\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n"+
				"Sec-WebSocket-Version: 13\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n\r\n"); err != nil {
				t.Fatal(err)
			}
			resp, err := http.ReadResponse(br, nil)
			if err != nil || resp.StatusCode != 101 {
				t.Fatalf("upgrade: %v, %v", resp, err)
			}
			echo := func(msg string) {
				t.Helper()
				if _, err := conn.Write(detachedFrame(1, []byte(msg))); err != nil {
					t.Fatal(err)
				}
				var head [2]byte
				if _, err := io.ReadFull(br, head[:]); err != nil {
					t.Fatalf("%s: %v", msg, err)
				}
				body := make([]byte, int(head[1]&0x7f))
				if _, err := io.ReadFull(br, body); err != nil || string(body) != msg {
					t.Fatalf("%s: got %q, %v", msg, body, err)
				}
			}
			echo("before")
			if err := <-atStart; err != nil {
				t.Errorf("the WebSocket context before the deadline: %v, want alive", err)
			}
			time.Sleep(2 * limit)
			echo("after")
			var code [2]byte
			binary.BigEndian.PutUint16(code[:], 1000)
			if _, err := conn.Write(detachedFrame(8, code[:])); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-got:
				if err != nil {
					t.Errorf("timeout returned %v for a WebSocket, want nil", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("the chain did not return")
			}
		})
	}
}

// detachedFrame is one masked client frame of under 126 bytes.
func detachedFrame(op byte, payload []byte) []byte {
	mask := [4]byte{1, 2, 3, 4}
	out := []byte{0x80 | op, 0x80 | byte(len(payload))}
	out = append(out, mask[:]...)
	for i, b := range payload {
		out = append(out, b^mask[i%4])
	}
	return out
}
