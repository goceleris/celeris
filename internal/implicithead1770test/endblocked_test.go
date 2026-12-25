package implicithead1770test

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// celeris#1770: a peer that reads nothing. Ending a detached response waits for
// a call running on one of its writers (native HTTP/1.1, between done and the
// handler's return), which appends to the connection's buffer and writes to a
// non-blocking socket: it never waits for the client. So done and the return do
// not hang behind such a peer: the handler's goroutine goes on, the request is
// released, and the writer's calls end in ErrStreamEnded.

type blocked1770 struct {
	returned, released chan time.Time
	ended              chan int  // bytes accepted when a Write answered ErrStreamEnded
	refused            chan bool // whether the engine had refused a Write before the return
}

// Where the return waits for a refused Write (native HTTP/1.1: the backlog cap
// has to be full), how long it waits for one. A race build on a slow runner
// fills the 64 MiB at about 13 MB/s; a Write never refused fails the test after
// this. Elsewhere a Write waits for the peer instead and is not refused: the
// return waits a while, with a Write under way.
const (
	refusalBound1770 = 30 * time.Second
	underWay1770     = 1500 * time.Millisecond
	// The bound of everything that only a hang would reach: far above what a
	// slow runner takes.
	hangBound1770 = 30 * time.Second
)

func blockedHandler1770(out blocked1770) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		doneFirst := c.Param("order") == "done-first"
		untilRefused := c.Param("until") == "refused"
		wait := underWay1770
		if untilRefused {
			wait = refusalBound1770
		}
		c.OnRelease(func() { out.released <- time.Now() })
		done := c.Detach()
		sw := c.StreamWriter()
		if err := sw.WriteHeader(200, nil); err != nil {
			return err
		}
		busy := make(chan struct{})
		gone := make(chan struct{})
		go func() {
			called := false
			end := func() {
				if !called {
					called = true
					done()
				}
			}
			defer end() // a detached Context is kept until done
			if doneFirst {
				end()
			}
			// Write on whatever a Write answers until the response has ended,
			// so that a call is running when the handler returns.
			chunk := bytes.Repeat([]byte("z"), 64<<10)
			accepted, signalled := 0, false
			signal := func(refused bool) {
				if !signalled {
					signalled = true
					out.refused <- refused
					close(busy)
				}
			}
			for start := time.Now(); time.Since(start) < wait+hangBound1770; {
				if !doneFirst {
					select {
					case <-gone:
						end() // after the return
					default:
					}
				}
				n, err := sw.Write(chunk)
				accepted += n
				// Past the native HTTP/1 cap (64 MiB) a writer that still
				// accepts gets one byte at a time, so that calls go on and
				// memory does not.
				if accepted > 80<<20 {
					chunk = chunk[:1]
				}
				// The return waits until the engine refuses a Write, or until
				// wait is up (refusalBound1770, underWay1770).
				switch {
				case err != nil:
					signal(true)
				case time.Since(start) > wait:
					signal(false)
				}
				if errors.Is(err, celeris.ErrStreamEnded) {
					select {
					case <-gone:
						out.ended <- accepted
						return
					default:
					}
				}
				if err != nil {
					time.Sleep(100 * time.Microsecond)
				}
			}
			signal(false)
			out.ended <- -accepted
		}()
		// A Write that waits for the client would keep the signal from coming:
		// the handler returns all the same.
		select {
		case <-busy:
		case <-time.After(wait + 500*time.Millisecond):
		}
		close(gone)
		out.returned <- time.Now()
		return nil
	}
}

// silentPeer1770 sends one GET and then reads nothing.
func silentPeer1770(t *testing.T, addr, proto, path string) {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.(*net.TCPConn).SetReadBuffer(4 << 10)
	_ = conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if proto == "h1" {
		if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: blocked1770\r\n\r\n", path); err != nil {
			t.Fatalf("send: %v", err)
		}
		return
	}
	if _, err := conn.Write([]byte(http2.ClientPreface)); err != nil {
		t.Fatalf("preface: %v", err)
	}
	fr := http2.NewFramer(conn, conn)
	if err := fr.WriteSettings(); err != nil {
		t.Fatalf("settings: %v", err)
	}
	var block bytes.Buffer
	enc := hpack.NewEncoder(&block)
	for _, f := range [][2]string{{":method", "GET"}, {":scheme", "http"}, {":authority", "blocked1770"}, {":path", path}} {
		_ = enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]})
	}
	if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: block.Bytes(), EndStream: true, EndHeaders: true}); err != nil {
		t.Fatalf("headers: %v", err)
	}
}

func TestSilentPeerDoesNotHoldTheReturn1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		for _, async := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/async=%v", cell.name, async), func(t *testing.T) {
				out := blocked1770{returned: make(chan time.Time, 1), released: make(chan time.Time, 1), ended: make(chan int, 1), refused: make(chan bool, 1)}
				r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
					s := celeris.New(celeris.Config{Engine: cell.engine, Addr: addr, AsyncHandlers: async, WriteTimeout: 30 * time.Second, ShutdownTimeout: 2 * time.Second})
					s.GET("/b/:until/:order", blockedHandler1770(out))
					s.GET("/next", func(c *celeris.Context) error { return c.String(200, markNext1770) })
					return s
				}, nativetest.Options[*celeris.Server]{})
				for _, proto := range []string{"h1", "h2"} {
					for _, order := range []string{"done-first", "return-first"} {
						t.Run(proto+"/"+order, func(t *testing.T) {
							// The cases the lock matters for: the engine's backlog
							// is full while calls go through it.
							until := "under-way"
							if cell.engine != celeris.Std && proto == "h1" {
								until = "refused"
							}
							silentPeer1770(t, r.Addr, proto, "/b/"+until+"/"+order)
							var returned, released time.Time
							select {
							case returned = <-out.returned:
							case <-time.After(refusalBound1770 + 5*time.Second):
								t.Fatal("the handler did not return")
							}
							// Other requests are served meanwhile.
							client, closeIdle := client1770(proto)
							defer closeIdle()
							client.Timeout = hangBound1770
							resp, err := client.Get("http://" + r.Addr + "/next")
							if err != nil {
								t.Errorf("a request beside the silent peer: %v", err)
							} else {
								_ = resp.Body.Close()
							}
							var accepted int
							select {
							case accepted = <-out.ended:
							case <-time.After(hangBound1770 + underWay1770):
								t.Fatal("the writing goroutine did not come back: a Write is waiting for the client")
							}
							select {
							case released = <-out.released:
							case <-time.After(3 * time.Second):
								t.Fatal("the request was not released: done plus return hang behind the peer")
							}
							// The goroutine reports once, before the handler returns
							// or, if it was stuck in a Write then, never.
							refused := false
							select {
							case refused = <-out.refused:
							default:
							}
							t.Logf("BLOCKED1770 %s async=%v %s %s: %d bytes accepted, a Write refused before the return: %v, released %v after it", cell.name, async, proto, order, accepted, refused, released.Sub(returned).Round(time.Millisecond))
							if until == "refused" && !refused {
								t.Errorf("the backlog cap was not reached before the return (%d bytes accepted)", accepted)
							}
							if accepted < 0 {
								t.Errorf("Write never answered ErrStreamEnded (%d bytes accepted)", -accepted)
							}
						})
					}
				}
			})
		}
	}
}
