//go:build linux

package celeris_test

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris"
)

// celeris#1768 at Shutdown's pool wait: the gate ends the detached producers,
// each closes its refused writer and calls done, and the close that follows done
// sends everything the engine had queued for a client that reads late, then ends
// the connection with a FIN. The rig is that of
// TestShutdownPoolWaitGateClosesIdleH1AndEndsDetached885, whose producers do not
// close the writer.
func TestShutdownGateDoneClosesWhenSent1768(t *testing.T) {
	const nH2, nBulk, chunk = 48, 4, 256 << 10
	// asyncBulk: the stream's route is an Async one, so its handler detaches on
	// a dispatch goroutine and the conn is promoted (r3 M1: its client used to
	// get no FIN).
	for _, e := range []struct {
		name      string
		eng       celeris.EngineType
		setup     func(*testing.T)
		asyncBulk bool
	}{
		{"epoll", celeris.Epoll, func(*testing.T) {}, false},
		{"epoll-async-route", celeris.Epoll, func(*testing.T) {}, true},
		{"adaptive-epoll", celeris.Adaptive, func(t *testing.T) { t.Setenv("CELERIS_ADAPTIVE_START", "epoll") }, false},
		{"adaptive-epoll-async-route", celeris.Adaptive, func(t *testing.T) { t.Setenv("CELERIS_ADAPTIVE_START", "epoll") }, true},
	} {
		t.Run(e.name, func(t *testing.T) {
			e.setup(t)
			entered := make(chan struct{}, nH2)
			release := make(chan struct{})
			var releaseOnce sync.Once
			releaseHeld := func() { releaseOnce.Do(func() { close(release) }) }
			defer releaseHeld()
			var okBytes [nBulk]atomic.Int64
			var firstErr [nBulk]atomic.Pointer[error]
			srv := startH2PoolServer759(t, e.eng, 20*time.Second, func(s *celeris.Server) {
				s.GET("/held", func(c *celeris.Context) error {
					entered <- struct{}{}
					<-release
					return c.String(http.StatusOK, "done")
				}).Async()
				// The stream's index is in the path: the client conn it belongs to
				// is not the order the server happens to accept them in.
				bulkRoute := s.GET("/bulk/:i", func(c *celeris.Context) error {
					i, convErr := strconv.Atoi(c.Param("i"))
					// A close function: the engines end this stream, and Shutdown does
					// not wait for it (celeris#1801).
					c.SetWSDetachClose(func() {})
					done := c.Detach()
					sw := c.StreamWriter()
					if sw == nil || convErr != nil || i < 0 || i >= nBulk {
						done()
						return errors.New("no stream writer")
					}
					if err := sw.WriteHeader(http.StatusOK, [][2]string{{"content-type", "application/octet-stream"}}); err != nil {
						done()
						return err
					}
					go func() {
						defer done()
						buf := bytes.Repeat([]byte{'x'}, chunk)
						for {
							if _, err := sw.Write(buf); err != nil {
								firstErr[i].Store(&err)
								// The refused stream is closed before done: its end
								// is then the close that follows done.
								_ = sw.Close()
								return
							}
							okBytes[i].Add(chunk)
							time.Sleep(10 * time.Millisecond)
						}
					}()
					return nil
				})
				if e.asyncBulk {
					bulkRoute.Async()
				}
			})

			var h2wg sync.WaitGroup
			for range nH2 {
				c, fr := dialH2759(t, srv.addr)
				writeH2Get759(t, fr, 1, "/held")
				h2wg.Add(1)
				go func() {
					defer h2wg.Done()
					frames759(c, fr, new(sync.Mutex), 15*time.Second, func(f http2.Frame) bool {
						d, ok := f.(*http2.DataFrame)
						return ok && d.StreamID == 1 && d.StreamEnded()
					})
				}()
			}
			for i := range nH2 {
				select {
				case <-entered:
				case <-time.After(10 * time.Second):
					t.Fatalf("only %d of %d held handlers started within 10s", i, nH2)
				}
			}

			// Detached streams to clients that read nothing until later: the
			// producers' bytes pile up in the engine's queues.
			bulk := make([]net.Conn, nBulk)
			for i := range bulk {
				c, err := net.Dial("tcp", srv.addr)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = c.Close() }()
				bulk[i] = c
				if _, err := io.WriteString(c, fmt.Sprintf("GET /bulk/%d HTTP/1.1\r\nHost: x\r\n\r\n", i)); err != nil {
					t.Fatal(err)
				}
			}
			for deadline := time.Now().Add(5 * time.Second); ; {
				ready := true
				for i := range okBytes {
					ready = ready && okBytes[i].Load() >= 4*chunk
				}
				if ready {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the producers wrote under 1 MiB each within 5s")
				}
				time.Sleep(10 * time.Millisecond)
			}

			begin := time.Now()
			srv.beginShutdown("Shutdown", 20*time.Second)

			// Producers ended with an error.
			time.Sleep(time.Until(begin.Add(1500 * time.Millisecond)))
			for i := range firstErr {
				p := firstErr[i].Load()
				if p == nil {
					t.Errorf("producer %d: Write still succeeded 1.5 s into the shutdown, while HTTP/2 handlers were running", i)
				} else if !errors.Is(*p, net.ErrClosed) {
					t.Errorf("producer %d: Write ended with %v, want an error wrapping net.ErrClosed", i, *p)
				}
			}

			// What was queued is flushed: read it all now, every stream at the
			// same time (a client that sat on a full window for seconds and
			// then reads one stream after the other waits for the TCP persist
			// timer of the others, which says nothing about the engine).
			type streamResult struct {
				got, ok int64
				err     error
				end     error // what the read after the flushed bytes met
			}
			results := make([]streamResult, nBulk)
			var rwg sync.WaitGroup
			for i, c := range bulk {
				ok := okBytes[i].Load()
				rwg.Add(1)
				go func() {
					defer rwg.Done()
					_ = c.SetReadDeadline(time.Now().Add(15 * time.Second))
					resp, err := http.ReadResponse(bufio.NewReader(c), nil)
					if err != nil {
						results[i] = streamResult{ok: ok, err: err}
						return
					}
					var got int64
					buf := make([]byte, 64<<10)
					for got < ok {
						n, err := resp.Body.Read(buf)
						got += int64(n)
						if err != nil {
							results[i] = streamResult{got: got, ok: ok, err: err}
							return
						}
					}
					// The stream is over: the gate ended it, and a client that gets no
					// FIN would wait for the end of the wait (up to the budget)
					// before it could reconnect elsewhere.
					// (A write that raced the gate may have been queued and sent
					// although its Write reported the close: read what is left, up
					// to the end of the stream.)
					_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
					var endErr error
					for endErr == nil {
						_, endErr = resp.Body.Read(buf)
					}
					results[i] = streamResult{got: got, ok: ok, end: endErr}
				}()
			}
			rwg.Wait()
			for i, r := range results {
				t.Logf("celeris1768 %s stream %d: %d of %d bytes written before the gate were received (%v)", e.name, i, r.got, r.ok, r.err)
				if r.err == nil && !errors.Is(r.end, io.EOF) && !errors.Is(r.end, io.ErrUnexpectedEOF) {
					t.Errorf("stream %d: after the flushed bytes the client read %v, 2 s on, want a FIN (EOF or unexpected EOF, not a reset or silence): the gate ended the stream but did not close its connection (celeris#1768)", i, r.end)
				}
				if r.err != nil || r.got < r.ok-chunk {
					t.Errorf("stream %d: the client received %d of the %d bytes whose writes had succeeded (%v): what the producer had queued was not flushed after the gate (celeris#1768)", i, r.got, r.ok, r.err)
				}
			}
			releaseHeld()
			h2wg.Wait()
			srv.waitStart(t, 25*time.Second)
		})
	}
}
