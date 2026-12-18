//go:build linux

package celeris_test

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// celeris#886 item 1: the delivery rule of Context.SetWSErrorHandler, as its
// godoc states it. One test per sentence the engine tests of celeris#908 and
// celeris#886 do not already pin:
//
//   - the handler gets the cause, and gets it before the detach-close function
//     runs (a peer that closes: the cause matches io.EOF);
//   - the close at the idle deadline does not call it, and runs
//     the detach-close function;
//   - a write the engine refuses calls it on the goroutine that wrote, with an
//     error that matches celeris.ErrStreamRefused.
//
// The delivery to a conn with no detach mutex, one rule on both engines, is
// pinned in internal/engine/epoll and internal/engine/iouring (the 908 and 886
// tests), and for a peer close on a sync route at the end of this file.
// These run on linux only. They were vetted for linux/amd64 and linux/arm64 on
// a laptop and are first run by CI.

var engines886 = []struct {
	name string
	eng  celeris.EngineType
}{{"epoll", celeris.Epoll}, {"io_uring", celeris.IOUring}, {"adaptive", celeris.Adaptive}}

// goid886 is the id of the calling goroutine, read from its stack header.
func goid886() uint64 {
	var buf [64]byte
	s := strings.TrimPrefix(string(buf[:runtime.Stack(buf[:], false)]), "goroutine ")
	id, _ := strconv.ParseUint(s[:strings.IndexByte(s, ' ')], 10, 64)
	return id
}

// rec886 records what the two hooks of one connection were called with, in the
// order they ran.
type rec886 struct {
	seq      atomic.Int32
	mu       sync.Mutex
	errs     []error
	errSeq   []int32
	errGid   []uint64
	closeSeq atomic.Int32
	closed   chan struct{}
	once     sync.Once
}

func newRec886() *rec886 { return &rec886{closed: make(chan struct{})} }

func (r *rec886) onError(err error) {
	g := goid886()
	r.mu.Lock()
	r.errs = append(r.errs, err)
	r.errSeq = append(r.errSeq, r.seq.Add(1))
	r.errGid = append(r.errGid, g)
	r.mu.Unlock()
}

func (r *rec886) onClose() {
	r.once.Do(func() {
		r.closeSeq.Store(r.seq.Add(1))
		close(r.closed)
	})
}

func (r *rec886) calls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.errs)
}

// get886 sends a GET for path and reads until the stream's first chunk has
// arrived, so the handler has detached and written.
func get886(t *testing.T, addr, path string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if _, err := conn.Write([]byte("GET " + path + " HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	p := make([]byte, 4096)
	for !strings.Contains(got.String(), first875) {
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		n, rerr := conn.Read(p)
		got.Write(p[:n])
		if rerr != nil {
			t.Fatalf("read before the first chunk: %v (got %q)", rerr, got.String())
		}
	}
	// Read what is still in flight (the chunk's closing CRLF): a close with
	// unread bytes is a reset, and a reset is an errno, not an EOF.
	for {
		_ = conn.SetReadDeadline(time.Now().Add(150 * time.Millisecond))
		if _, rerr := conn.Read(p); rerr != nil {
			break
		}
	}
	return conn
}

// A detached stream that installs both hooks, writes one chunk and waits for
// the connection to close. idle asks the engine to close it as idle at once
// (SetWSIdleDeadline(1), the call the SSE middleware makes when its stream
// ends).
func detachedRoute886(r *rec886, async, idle bool) func(*celeris.Server) {
	return func(s *celeris.Server) {
		rt := s.GET("/h886", func(c *celeris.Context) error {
			sw := c.StreamWriter()
			if sw == nil {
				return fmt.Errorf("no StreamWriter")
			}
			c.SetWSErrorHandler(r.onError)
			c.SetWSDetachClose(r.onClose)
			done := c.Detach()
			go func() {
				defer done()
				_ = sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}})
				_, _ = sw.Write([]byte(first875))
				_ = sw.Flush()
				if idle {
					c.SetWSIdleDeadline(1)
				}
				select {
				case <-r.closed:
				case <-time.After(10 * time.Second):
				}
			}()
			return nil
		})
		if async {
			rt.Async()
		}
	}
}

// The peer closes (a FIN, no data in flight): the handler is called with an
// error that matches io.EOF, and before the detach-close function runs.
func TestWSErrorHandlerGetsPeerCloseBeforeDetachClose886(t *testing.T) {
	for _, e := range engines886 {
		for _, async := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/async=%v", e.name, async), func(t *testing.T) {
				r := newRec886()
				addr := startServerConfig761(t, celeris.Config{Engine: e.eng, Protocol: celeris.HTTP1}, detachedRoute886(r, async, false))
				conn := get886(t, addr, "/h886")
				_ = conn.Close()
				select {
				case <-r.closed:
				case <-time.After(8 * time.Second):
					t.Fatal("the detach-close function did not run within 8s of the peer closing")
				}
				r.mu.Lock()
				defer r.mu.Unlock()
				if len(r.errs) == 0 {
					t.Fatal("the connection closed on the peer's FIN and the error handler was never called")
				}
				if !errors.Is(r.errs[0], io.EOF) {
					t.Errorf("the first error is %v, want one that matches io.EOF", r.errs[0])
				}
				if cs := r.closeSeq.Load(); r.errSeq[0] > cs {
					t.Errorf("the error handler ran at step %d, after the detach-close function at step %d", r.errSeq[0], cs)
				}
			})
		}
	}
}

// The close at the idle deadline runs the detach-close function
// and does not call the error handler.
func TestWSErrorHandlerNotCalledOnIdleClose886(t *testing.T) {
	for _, e := range engines886 {
		for _, async := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/async=%v", e.name, async), func(t *testing.T) {
				r := newRec886()
				addr := startServerConfig761(t, celeris.Config{Engine: e.eng, Protocol: celeris.HTTP1}, detachedRoute886(r, async, true))
				_ = get886(t, addr, "/h886") // the peer stays connected and silent
				select {
				case <-r.closed:
				case <-time.After(8 * time.Second):
					t.Fatal("the detach-close function did not run within 8s of the idle deadline")
				}
				time.Sleep(200 * time.Millisecond)
				if n := r.calls(); n != 0 {
					t.Errorf("the error handler was called %d times for an idle close (first: %v): the godoc says it is not", n, r.errs[0])
				}
			})
		}
	}
}

// A write the engine refuses (the peer reads nothing and 64 MiB are unsent)
// calls the handler on the goroutine that wrote, before that write returns,
// with an error that matches ErrStreamRefused.
func TestWSErrorHandlerRefusedWriteRunsOnWritersGoroutine886(t *testing.T) {
	for _, e := range engines886 {
		for _, async := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/async=%v", e.name, async), func(t *testing.T) {
				r := newRec886()
				type outcome struct {
					writerGid uint64
					writes    int
				}
				res := make(chan outcome, 1)
				addr := startServerConfig761(t, celeris.Config{Engine: e.eng, Protocol: celeris.HTTP1}, func(s *celeris.Server) {
					rt := s.GET("/ref886", func(c *celeris.Context) error {
						sw := c.StreamWriter()
						if sw == nil {
							return fmt.Errorf("no StreamWriter")
						}
						c.SetWSErrorHandler(r.onError)
						c.SetWSDetachClose(r.onClose)
						done := c.Detach()
						go func() {
							defer done()
							o := outcome{writerGid: goid886()}
							_ = sw.WriteHeader(200, [][2]string{{"content-type", "application/octet-stream"}})
							chunk := make([]byte, 1<<20)
							for o.writes < 400 && r.calls() == 0 {
								if _, err := sw.Write(chunk); err != nil {
									break
								}
								o.writes++
							}
							res <- o
						}()
						return nil
					})
					if async {
						rt.Async()
					}
				})
				conn := dialSmallRcvBuf1695(t, addr) // reads nothing
				if _, err := conn.Write([]byte("GET /ref886 HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
					t.Fatal(err)
				}
				var o outcome
				select {
				case o = <-res:
				case <-time.After(60 * time.Second):
					t.Fatal("the writer did not finish")
				}
				r.mu.Lock()
				defer r.mu.Unlock()
				if len(r.errs) == 0 {
					t.Fatalf("%d MiB were written to a peer that reads nothing and the error handler was never called", o.writes)
				}
				if !errors.Is(r.errs[0], celeris.ErrStreamRefused) {
					t.Errorf("the first error is %v, want one that matches celeris.ErrStreamRefused", r.errs[0])
				}
				if r.errGid[0] != o.writerGid {
					t.Errorf("the handler ran on goroutine %d, the write was on goroutine %d: the godoc says a refused write calls it on the writer's goroutine", r.errGid[0], o.writerGid)
				}
			})
		}
	}
}

// A sync route that installs the handler and does not detach has no detach
// mutex. The engine still calls the handler when the peer ends the connection,
// inline on its own thread, on epoll and on io_uring alike: a close is an error
// that matches io.EOF, a reset one that matches ECONNRESET (or io.EOF, by kernel
// timing).
func TestWSErrorHandlerSyncNoDetachGetsPeerEnd886(t *testing.T) {
	for _, e := range engines886 {
		for _, mode := range []string{"close", "reset"} {
			t.Run(fmt.Sprintf("%s/%s", e.name, mode), func(t *testing.T) {
				errs := make(chan error, 8)
				addr := startServerConfig761(t, celeris.Config{Engine: e.eng, Protocol: celeris.HTTP1}, func(s *celeris.Server) {
					s.GET("/sync886", func(c *celeris.Context) error {
						c.SetWSErrorHandler(func(err error) {
							select {
							case errs <- err:
							default:
							}
						})
						return c.String(http.StatusOK, "ok")
					})
				})
				conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = conn.Close() })
				if _, err := conn.Write([]byte("GET /sync886 HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
					t.Fatal(err)
				}
				// Read the whole response, so that the close that follows has no
				// unread bytes behind it and is a FIN, not a reset of its own.
				_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
				resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
				if err != nil {
					t.Fatalf("read the response: %v", err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != http.StatusOK {
					t.Fatalf("status %d, want 200", resp.StatusCode)
				}
				select {
				case err := <-errs:
					t.Fatalf("the handler was called with %v while the peer was still connected", err)
				default:
				}
				if mode == "reset" {
					_ = conn.(*net.TCPConn).SetLinger(0)
				}
				_ = conn.Close()
				select {
				case err := <-errs:
					switch mode {
					case "close":
						if !errors.Is(err, io.EOF) {
							t.Errorf("the peer closed, the handler got %v, want one that matches io.EOF", err)
						}
					default:
						if !errors.Is(err, syscall.ECONNRESET) && !errors.Is(err, io.EOF) {
							t.Errorf("the peer reset, the handler got %v, want one that matches ECONNRESET or io.EOF", err)
						}
					}
				case <-time.After(8 * time.Second):
					t.Fatal("the peer ended a sync connection with no detach mutex and the handler was never called within 8s")
				}
			})
		}
	}
}
