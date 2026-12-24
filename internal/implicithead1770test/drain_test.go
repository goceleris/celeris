package implicithead1770test

import (
	"bufio"
	"bytes"
	"context"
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
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// celeris#1770: every byte the server accepted reaches a client that reads, also
// one that starts late, when the response is complete and when done() closes it
// as cut, with the server running and while it shuts down. A connection that is
// closed as cut is closed once its queued bytes have been sent
// (stream.CloseWhenSent), not one second after, as an expired idle deadline
// gave them.

const (
	drainBody1770  = 6 << 20
	drainChunk1770 = 64 << 10
	// drainLate1770 is how long a client reads nothing: longer than the second
	// an expired idle deadline gives the queued bytes.
	drainLate1770 = 3 * time.Second
)

// startDrain1770 is startServer1770 for a test that shuts the server down
// itself: it returns the server.
func startDrain1770(t *testing.T, cell cell1770, register func(s *celeris.Server)) *nativetest.Started[*celeris.Server] {
	t.Helper()
	r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
		s := celeris.New(celeris.Config{
			Engine:          cell.engine,
			Addr:            addr,
			AsyncHandlers:   true,
			Workers:         2,
			WriteTimeout:    20 * time.Second,
			ShutdownTimeout: 20 * time.Second,
		})
		register(s)
		return s
	}, nativetest.Options[*celeris.Server]{})
	if info := r.Server.EngineInfo(); info == nil || info.Type != cell.engine {
		t.Fatalf("the server for %s runs %+v", cell.name, info)
	}
	return r
}

// drainHandler1770 writes drainBody1770 bytes from a goroutine the handler
// waits for, so that it works on every engine and protocol. Kinds: "done" ends
// with done() alone (completed by done), "closed" with Close and done(),
// "short" declares one byte more than it writes (cut), "error" returns an error
// after done (cut on the native engines; net/http ends it as whole).
func drainHandler1770(c *celeris.Context) error {
	kind := c.Param("kind")
	done := c.Detach()
	sw := c.StreamWriter()
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer done()
		var head [][2]string
		if kind == "short" {
			head = [][2]string{{"content-length", strconv.Itoa(drainBody1770 + 1)}}
		}
		if err := sw.WriteHeader(200, head); err != nil {
			return
		}
		piece := bytes.Repeat([]byte("x"), drainChunk1770)
		for range drainBody1770 / drainChunk1770 {
			if _, err := sw.Write(piece); err != nil {
				return
			}
		}
		if kind == "closed" {
			_ = sw.Close()
		}
	}()
	<-finished
	if kind == "error" {
		return errors.New("late1770")
	}
	return nil
}

// drainGot1770 is what a late client read: the body bytes, and how the response
// ended.
type drainGot1770 struct {
	n     int
	whole bool
	end   string
}

// smallWindow1770 keeps the client's receive buffer small, so that what it does
// not read stays queued in the server.
func smallWindow1770(c net.Conn) {
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetReadBuffer(32 << 10)
	}
}

// drainH1 sends GET path over HTTP/1.1 and returns the function that reads the
// response.
func drainH1(t *testing.T, addr, path string) func() drainGot1770 {
	t.Helper()
	c := dialH1(t, addr)
	smallWindow1770(c.conn)
	c.send(path)
	return func() (got drainGot1770) {
		_ = c.conn.SetReadDeadline(time.Now().Add(20 * time.Second))
		resp, err := http.ReadResponse(bufio.NewReader(c.conn), nil)
		if err != nil {
			got.end = err.Error()
			return got
		}
		buf := make([]byte, 64<<10)
		for {
			n, err := resp.Body.Read(buf)
			got.n += n
			if err != nil {
				got.whole = errors.Is(err, io.EOF)
				got.end = err.Error()
				return got
			}
		}
	}
}

// drainH2 is drainH1 over h2c, with flow-control windows that hold the whole
// body, so that only the client's not reading holds it back. whole is
// END_STREAM with the declared content-length, if any, read in full (a shorter
// body is a malformed response, RFC 9113 section 8.1.1); RST_STREAM or a lost
// connection is not. The client answers the server's SETTINGS before it stops
// reading and sends nothing after that: what a client sends to a connection the
// server has closed resets it.
func drainH2(t *testing.T, addr, path string) func() drainGot1770 {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	smallWindow1770(conn)
	fr := http2.NewFramer(conn, conn)
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, http2.ClientPreface); err != nil {
		t.Fatalf("preface: %v", err)
	}
	if err := fr.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: 1 << 26}); err != nil {
		t.Fatalf("settings: %v", err)
	}
	if err := fr.WriteWindowUpdate(0, 1<<26); err != nil {
		t.Fatalf("window: %v", err)
	}
	writeGet1770(t, fr, path)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	first, err := fr.ReadFrame()
	if err != nil {
		t.Fatalf("server preface: %v", err)
	}
	if sf, ok := first.(*http2.SettingsFrame); !ok || sf.IsAck() {
		t.Fatalf("server preface: got %v, want SETTINGS", first.Header())
	}
	if err := fr.WriteSettingsAck(); err != nil {
		t.Fatalf("settings ack: %v", err)
	}
	fr.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	return func() (got drainGot1770) {
		_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
		declared := -1
		end := func() drainGot1770 {
			got.whole, got.end = declared < 0 || got.n == declared, "END_STREAM"
			return got
		}
		for {
			f, err := fr.ReadFrame()
			if err != nil {
				got.end = err.Error()
				return got
			}
			switch f := f.(type) {
			case *http2.DataFrame:
				got.n += len(f.Data())
				if f.StreamEnded() {
					return end()
				}
			case *http2.MetaHeadersFrame:
				for _, h := range f.Fields {
					if h.Name == "content-length" {
						if n, err := strconv.Atoi(h.Value); err == nil {
							declared = n
						}
					}
				}
				if f.StreamEnded() {
					return end()
				}
			case *http2.RSTStreamFrame:
				got.end = fmt.Sprintf("RST_STREAM %v", f.ErrCode)
				return got
			}
		}
	}
}

// writeGet1770 sends GET path as stream 1.
func writeGet1770(t *testing.T, fr *http2.Framer, path string) {
	t.Helper()
	var hb bytes.Buffer
	enc := hpack.NewEncoder(&hb)
	for _, h := range [][2]string{{":method", "GET"}, {":scheme", "http"}, {":authority", "implicithead1770"}, {":path", path}} {
		if err := enc.WriteField(hpack.HeaderField{Name: h[0], Value: h[1]}); err != nil {
			t.Fatalf("hpack: %v", err)
		}
	}
	if err := fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: hb.Bytes(), EndStream: true, EndHeaders: true}); err != nil {
		t.Fatalf("headers: %v", err)
	}
}

// TestSlowReaderGetsEveryByte1770: a client that reads nothing for drainLate1770
// gets every byte of a response done() ended, complete or cut, with the server
// running and with Shutdown begun while the bytes are queued. A cut response is
// never read as a whole one.
func TestSlowReaderGetsEveryByte1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			for _, shutdown := range []bool{false, true} {
				t.Run(map[bool]string{false: "running", true: "shutdown"}[shutdown], func(t *testing.T) {
					r := startDrain1770(t, cell, func(s *celeris.Server) { s.GET("/drain/:kind", drainHandler1770).Async() })
					type ask struct {
						proto, kind string
						read        func() drainGot1770
						got         drainGot1770
					}
					var asks []*ask
					for _, kind := range []string{"done", "closed", "short", "error"} {
						if kind == "error" && cell.engine == celeris.Std {
							continue // net/http ends it as whole, as on main
						}
						asks = append(asks,
							&ask{proto: "h1", kind: kind, read: drainH1(t, r.Addr, "/drain/"+kind)},
							&ask{proto: "h2", kind: kind, read: drainH2(t, r.Addr, "/drain/"+kind)})
					}
					begin := time.Now()
					stopped := make(chan struct{})
					if shutdown {
						time.Sleep(time.Second)
						go func() {
							defer close(stopped)
							ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
							defer cancel()
							_ = r.Server.Shutdown(ctx)
						}()
					}
					time.Sleep(time.Until(begin.Add(drainLate1770)))
					var wg sync.WaitGroup
					for _, a := range asks {
						wg.Add(1)
						go func() { defer wg.Done(); a.got = a.read() }()
					}
					wg.Wait()
					for _, a := range asks {
						t.Run(a.proto+"/"+a.kind, func(t *testing.T) {
							wantWhole := a.kind == "done" || a.kind == "closed"
							t.Logf("DRAIN1770 %d of %d bytes, whole=%v (%s)", a.got.n, drainBody1770, a.got.whole, a.got.end)
							if a.got.n != drainBody1770 || a.got.whole != wantWhole {
								t.Errorf("the client read %d of %d bytes, whole=%v (%s); want every byte and whole=%v",
									a.got.n, drainBody1770, a.got.whole, a.got.end, wantWhole)
							}
							// A cut HTTP/1.1 response ends with its connection, not with a
							// read that times out.
							if !wantWhole && a.proto == "h1" && a.got.end != io.ErrUnexpectedEOF.Error() {
								t.Errorf("the cut response ended with %q, want %v", a.got.end, io.ErrUnexpectedEOF)
							}
						})
					}
					if shutdown {
						select {
						case <-stopped:
						case <-time.After(30 * time.Second):
							t.Error("Shutdown did not return")
						}
					}
				})
			}
		})
	}
}

// TestShutdownGateCutKeepsAcceptedBytes1770: Shutdown with HTTP/2 handlers still
// running ends a detached stream that is still being written (the pool wait's
// gate, celeris#885 item 49): its producer's Write fails and it calls done(),
// which closes the response as cut. The client, late to read, still gets every
// byte whose Write had succeeded.
func TestShutdownGateCutKeepsAcceptedBytes1770(t *testing.T) {
	const nH2 = 32
	for _, cell := range cells1770(t) {
		if cell.engine == celeris.Std {
			continue // net/http's Shutdown waits for the handler; nothing is gated
		}
		t.Run(cell.name, func(t *testing.T) {
			entered := make(chan struct{}, nH2)
			release := make(chan struct{})
			releaseHeld := sync.OnceFunc(func() { close(release) })
			defer releaseHeld()
			var accepted atomic.Int64
			ended := make(chan error, 1)
			r := startDrain1770(t, cell, func(s *celeris.Server) {
				s.GET("/held", func(c *celeris.Context) error {
					entered <- struct{}{}
					<-release
					return c.String(200, "done")
				}).Async()
				s.GET("/bulk", func(c *celeris.Context) error {
					done := c.Detach()
					sw := c.StreamWriter()
					if err := sw.WriteHeader(200, nil); err != nil {
						done()
						return err
					}
					go func() {
						defer done()
						piece := bytes.Repeat([]byte("x"), drainChunk1770)
						for {
							if _, err := sw.Write(piece); err != nil {
								ended <- err
								return
							}
							accepted.Add(drainChunk1770)
							time.Sleep(5 * time.Millisecond)
						}
					}()
					return nil
				})
			})
			for range nH2 {
				read := drainH2(t, r.Addr, "/held")
				go read()
			}
			for i := range nH2 {
				select {
				case <-entered:
				case <-time.After(10 * time.Second):
					t.Fatalf("only %d of %d held handlers started", i, nH2)
				}
			}
			read := drainH1(t, r.Addr, "/bulk")
			for deadline := time.Now().Add(10 * time.Second); accepted.Load() < drainBody1770; time.Sleep(5 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("the producer wrote %d bytes in 10s", accepted.Load())
				}
			}
			stopped := make(chan struct{})
			go func() {
				defer close(stopped)
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				_ = r.Server.Shutdown(ctx)
			}()
			select {
			case <-ended:
			case <-time.After(10 * time.Second):
				t.Fatal("the producer's Write did not fail after Shutdown began")
			}
			time.Sleep(drainLate1770)
			ok := int(accepted.Load())
			got := read()
			releaseHeld()
			t.Logf("DRAIN1770 gate %s: %d bytes of %d accepted, whole=%v (%s)", cell.name, got.n, ok, got.whole, got.end)
			if got.n < ok || got.whole {
				t.Errorf("the client read %d of the %d accepted bytes, whole=%v (%s); want every one and a cut response", got.n, ok, got.whole, got.end)
			}
			select {
			case <-stopped:
			case <-time.After(30 * time.Second):
				t.Error("Shutdown did not return")
			}
		})
	}
}
