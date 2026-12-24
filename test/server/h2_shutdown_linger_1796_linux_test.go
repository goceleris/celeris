//go:build linux

package celeris_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
)

// celeris#1796: Shutdown closed HTTP/2 connections with close(2) while the
// end of a complete response was still in the kernel's send queue and the
// client was still sending WINDOW_UPDATEs. Those made the socket send a reset,
// which destroyed the queued bytes. HTTP/2 connections now go through the
// lingering close of celeris#1695 at shutdown (half-close, read and discard,
// then close). The "lingering close control" CI step builds these tests with
// tag celeris_nolinger and requires the delivery tests to fail.

const (
	h2Body1796   = 6 << 20
	h2First1796  = 256 << 10
	h2Budget1796 = 20 * time.Second
	h2Runs1796   = 3
	// h2Pause1796 is how long the paused reader stops after its first bytes,
	// while Shutdown waits on the response that flow control holds back. With
	// 500 ms the paused cells lost nothing without the linger; with 2 s they do.
	h2Pause1796 = 2 * time.Second
	// h2Window1796 is a client stream window larger than the response, so all
	// of it can sit in the kernel's send queue at the close.
	h2Window1796 = 16 << 20
)

// At the io_uring base tier only io_uring is run: epoll does not use io_uring's
// tiers, and its cells, with adaptive's, run at the full tier in the unit and
// linger-close jobs. The base-tier job's test/server half has little time to
// spare under its per-binary limit.
var h2Engines1796 = h2EnginesForTier1796()

func h2EnginesForTier1796() []struct {
	name string
	eng  celeris.EngineType
} {
	all := []struct {
		name string
		eng  celeris.EngineType
	}{{"epoll", celeris.Epoll}, {"io_uring", celeris.IOUring}, {"adaptive", celeris.Adaptive}}
	if os.Getenv("CELERIS_MAX_IOURING_TIER") == "base" {
		return all[1:2]
	}
	return all
}

func h2Pattern1796(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*7 + i>>13)
	}
	return b
}

// h2Routes1796 serves body on /blob (Context.Blob), /stream (StreamWriter),
// and both again as async routes, which run on the HTTP/2 worker pool.
func h2Routes1796(body []byte) func(*celeris.Server) {
	return func(s *celeris.Server) {
		blob := func(c *celeris.Context) error {
			return c.Blob(http.StatusOK, "application/octet-stream", body)
		}
		stream := func(c *celeris.Context) error {
			sw := c.StreamWriter()
			if err := sw.WriteHeader(http.StatusOK, nil); err != nil {
				return err
			}
			for off := 0; off < len(body); off += 64 << 10 {
				if _, err := sw.Write(body[off:min(off+64<<10, len(body))]); err != nil {
					return err
				}
			}
			return sw.Close()
		}
		s.GET("/blob", blob)
		s.GET("/stream", stream)
		s.GET("/ablob", blob).Async()
		s.GET("/astream", stream).Async()
	}
}

// start1796 starts a server with no readiness request, so it has no
// connection of its own to close. done receives Start's return.
func start1796(t *testing.T, cfg celeris.Config, routes func(*celeris.Server)) (*celeris.Server, string, chan error) {
	t.Helper()
	return startPicked1104(t, cfg, routes, func(*celeris.Server, string, <-chan error) error { return nil })
}

// shutdown1796 begins s.Shutdown with the given budget (0: none) and returns
// its result on a channel.
func shutdown1796(s *celeris.Server, budget time.Duration) <-chan error {
	out := make(chan error, 1)
	go func() {
		ctx, cancel := context.Background(), context.CancelFunc(func() {})
		if budget > 0 {
			ctx, cancel = context.WithTimeout(ctx, budget)
		}
		defer cancel()
		out <- s.Shutdown(ctx)
	}()
	return out
}

// stopped1796 waits for Start to return: Shutdown returns at its ctx whatever
// the engine does, so the engine's own stop is the measure.
func stopped1796(t *testing.T, done <-chan error, within time.Duration) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(within):
		t.Fatalf("Start had not returned %v after Shutdown began", within)
	}
}

func h2Transport1796(t *testing.T, window int) *http2.Transport { //nolint:staticcheck // SA1019: x/net's h2c client.
	t.Helper()
	tr := &http2.Transport{} //nolint:staticcheck // SA1019: as above.
	if window > 0 {
		var err error
		tr, err = http2.ConfigureTransports(&http.Transport{HTTP2: &http.HTTP2Config{ //nolint:staticcheck // SA1019: as above.
			MaxReceiveBufferPerStream:     window,
			MaxReceiveBufferPerConnection: 64 << 20,
		}})
		if err != nil {
			t.Fatal(err)
		}
	}
	tr.AllowHTTP = true                                                                                    //nolint:staticcheck // SA1019: as above.
	tr.DialTLSContext = func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) { //nolint:staticcheck // SA1019: as above.
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	return tr
}

// h2Get1796 asks path over tr and returns the response with its first
// h2First1796 bytes read and checked.
func h2Get1796(ctx context.Context, t *testing.T, tr *http2.Transport, addr, path string, want []byte) *http.Response { //nolint:staticcheck // SA1019: x/net's h2c client.
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.RoundTrip(req) //nolint:staticcheck // SA1019: as above.
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	if resp.ProtoMajor != 2 || resp.StatusCode != http.StatusOK {
		t.Fatalf("answered HTTP/%d status %d, want HTTP/2 200", resp.ProtoMajor, resp.StatusCode)
	}
	first := make([]byte, h2First1796)
	if _, err := io.ReadFull(resp.Body, first); err != nil {
		t.Fatalf("first bytes: %v", err)
	}
	if !bytes.Equal(first, want[:h2First1796]) {
		t.Fatal("the first bytes differ from the body")
	}
	return resp
}

// TestH2ShutdownDeliversWhole1796: a response that is being read when
// Shutdown begins arrives whole, from x/net's client, on every native engine,
// for Blob and StreamWriter, inline and async, for a fast reader, a reader
// that pauses, and a reader whose window holds the whole response. std is the
// control.
func TestH2ShutdownDeliversWhole1796(t *testing.T) {
	want := h2Pattern1796(h2Body1796)
	readers := []struct {
		name   string
		window int
		pause  time.Duration
	}{{"fast", 0, 0}, {"pause", 0, h2Pause1796}, {"window16m", h2Window1796, 0}}
	engines := append(append([]struct {
		name string
		eng  celeris.EngineType
	}{}, h2Engines1796...), struct {
		name string
		eng  celeris.EngineType
	}{"std", celeris.Std})
	for _, e := range engines {
		t.Run(e.name, func(t *testing.T) {
			for _, path := range []string{"/blob", "/stream", "/ablob", "/astream"} {
				for _, r := range readers {
					if e.eng == celeris.Std && r.pause > 0 {
						continue // a control: the pause would only add time
					}
					t.Run(path[1:]+"/"+r.name, func(t *testing.T) {
						for run := range h2Runs1796 {
							s, addr, done := start1796(t, celeris.Config{Engine: e.eng, Protocol: celeris.H2C}, h2Routes1796(want))
							tr := h2Transport1796(t, r.window)
							ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
							resp := h2Get1796(ctx, t, tr, addr, path, want)
							shut := shutdown1796(s, h2Budget1796)
							time.Sleep(r.pause)
							rest, err := io.ReadAll(resp.Body)
							if got := h2First1796 + len(rest); err != nil || got != len(want) {
								t.Errorf("run %d: %d of %d body bytes, then %v", run, got, len(want), err)
							} else if !bytes.Equal(rest, want[h2First1796:]) {
								t.Errorf("run %d: the body differs", run)
							}
							_ = resp.Body.Close()
							cancel()
							tr.CloseIdleConnections() //nolint:staticcheck // SA1019: as above.
							if err := <-shut; err != nil {
								t.Errorf("run %d: Shutdown: %v", run, err)
							}
							stopped1796(t, done, 10*time.Second)
						}
					})
				}
			}
		})
	}
}

// h2Raw1796 is a bare HTTP/2 client on stream 1: what x/net's client cannot be
// made to do (never reading, sending on after the GOAWAY, an h2c Upgrade).
type h2Raw1796 struct {
	c  *net.TCPConn
	br *bufio.Reader
	fr *http2.Framer
	mu sync.Mutex // the framer's writes
}

// dialH2Raw1796 dials addr and asks path on stream 1, with stream and
// connection windows far larger than any body here. rcvbuf > 0 sets the
// receive buffer; pace > 0 sleeps before every read of at most 16 KiB.
// upgrade asks with an HTTP/1.1 Upgrade: h2c instead of the preface.
func dialH2Raw1796(t *testing.T, addr, path string, upgrade bool, rcvbuf int, pace time.Duration) *h2Raw1796 {
	t.Helper()
	var c *net.TCPConn
	if rcvbuf > 0 {
		c = dialSmallRcvBuf1695(t, addr)
	} else {
		nc, err := net.DialTimeout("tcp", addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		c = nc.(*net.TCPConn)
		t.Cleanup(func() { _ = c.Close() })
	}
	_ = c.SetDeadline(time.Now().Add(40 * time.Second))
	var rd io.Reader = c
	if pace > 0 {
		rd = pacedReader1695{c, pace}
	}
	h := &h2Raw1796{c: c, br: bufio.NewReaderSize(rd, 16<<10)}
	h.fr = http2.NewFramer(c, h.br)
	if upgrade {
		var st [6]byte
		binary.BigEndian.PutUint16(st[:2], uint16(http2.SettingInitialWindowSize))
		binary.BigEndian.PutUint32(st[2:], h2Window1796)
		req := "GET " + path + " HTTP/1.1\r\nHost: x\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: " +
			base64.RawURLEncoding.EncodeToString(st[:]) + "\r\n\r\n"
		if _, err := io.WriteString(c, req); err != nil {
			t.Fatal(err)
		}
		status, err := h.br.ReadString('\n')
		if err != nil || len(status) < 12 || status[9:12] != "101" {
			t.Fatalf("no upgrade: %q, %v", status, err)
		}
		for line := status; line != "\r\n"; {
			if line, err = h.br.ReadString('\n'); err != nil {
				t.Fatalf("101 head: %v", err)
			}
		}
	}
	if _, err := io.WriteString(c, http2.ClientPreface); err != nil {
		t.Fatal(err)
	}
	if err := h.fr.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: h2Window1796}); err != nil {
		t.Fatal(err)
	}
	if err := h.fr.WriteWindowUpdate(0, 64<<20); err != nil {
		t.Fatal(err)
	}
	if !upgrade {
		var hb bytes.Buffer
		enc := hpack.NewEncoder(&hb)
		for _, f := range [][2]string{{":method", "GET"}, {":scheme", "http"}, {":authority", "x"}, {":path", path}} {
			if err := enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]}); err != nil {
				t.Fatal(err)
			}
		}
		if err := h.fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: hb.Bytes(), EndStream: true, EndHeaders: true}); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

// write writes a frame, ignoring an error: once the server has ended the
// connection a client's writes fail, and what matters is what it reads.
func (h *h2Raw1796) write(f func(*http2.Framer) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	_ = h.c.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	_ = f(h.fr)
}

// pingEvery sends a PING every d until stop is called.
func (h *h2Raw1796) pingEvery(d time.Duration) (stop func()) {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(d)
		defer tick.Stop()
		for {
			select {
			case <-quit:
				return
			case <-tick.C:
				h.write(func(fr *http2.Framer) error { return fr.WritePing(false, [8]byte{1}) })
			}
		}
	}()
	return sync.OnceFunc(func() { close(quit); <-done })
}

// response reads stream 1's response: it compares each DATA byte with want,
// returns window as x/net's client does, and calls onFirst at the first DATA
// frame. It returns at END_STREAM (nil) or at the first read error.
func (h *h2Raw1796) response(want []byte, onFirst func()) (n int, err error) {
	unsent := 0
	for {
		f, err := h.fr.ReadFrame()
		if err != nil {
			return n, err
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				h.write(func(fr *http2.Framer) error { return fr.WriteSettingsAck() })
			}
		case *http2.PingFrame:
			if !f.IsAck() {
				h.write(func(fr *http2.Framer) error { return fr.WritePing(true, f.Data) })
			}
		case *http2.RSTStreamFrame:
			return n, fmt.Errorf("RST_STREAM %v", f.ErrCode)
		case *http2.DataFrame:
			d := f.Data()
			if n+len(d) > len(want) || !bytes.Equal(d, want[n:n+len(d)]) {
				return n, errors.New("the body differs")
			}
			if n == 0 && onFirst != nil {
				onFirst()
			}
			n += len(d)
			if unsent += len(d); unsent >= 16<<10 {
				inc := uint32(unsent)
				unsent = 0
				h.write(func(fr *http2.Framer) error {
					if err := fr.WriteWindowUpdate(0, inc); err != nil {
						return err
					}
					return fr.WriteWindowUpdate(1, inc)
				})
			}
			if f.StreamEnded() {
				return n, nil
			}
		case *http2.HeadersFrame:
			if f.StreamEnded() {
				return n, nil
			}
		}
	}
}

// wholeThenEOF reads the response and then the frames after it (the GOAWAY)
// to the end of the stream, which must be a clean one: a reset is a failure.
func (h *h2Raw1796) wholeThenEOF(t *testing.T, want []byte, onFirst func()) {
	t.Helper()
	n, err := h.response(want, onFirst)
	if err != nil || n != len(want) {
		t.Fatalf("%d of %d body bytes, then %v", n, len(want), err)
	}
	for {
		if _, err := h.fr.ReadFrame(); err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("after the whole response the stream ended with %v, want a clean end", err)
			}
			return
		}
	}
}

// TestH2ShutdownProtocolShapes1796: on an Auto server both ways into HTTP/2,
// prior knowledge and the h2c Upgrade, deliver the whole response under
// Shutdown.
func TestH2ShutdownProtocolShapes1796(t *testing.T) {
	want := h2Pattern1796(h2Body1796)
	for _, e := range h2Engines1796 {
		t.Run(e.name, func(t *testing.T) {
			t.Run("prior-knowledge", func(t *testing.T) {
				for run := range h2Runs1796 {
					s, addr, done := start1796(t, celeris.Config{Engine: e.eng, Protocol: celeris.Auto}, h2Routes1796(want))
					tr := h2Transport1796(t, h2Window1796)
					ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
					resp := h2Get1796(ctx, t, tr, addr, "/blob", want)
					shut := shutdown1796(s, h2Budget1796)
					rest, err := io.ReadAll(resp.Body)
					if got := h2First1796 + len(rest); err != nil || got != len(want) {
						t.Errorf("run %d: %d of %d body bytes, then %v", run, got, len(want), err)
					}
					_ = resp.Body.Close()
					cancel()
					tr.CloseIdleConnections() //nolint:staticcheck // SA1019: as above.
					<-shut
					stopped1796(t, done, 10*time.Second)
				}
			})
			t.Run("h2c-upgrade", func(t *testing.T) {
				for range h2Runs1796 {
					s, addr, done := start1796(t, celeris.Config{Engine: e.eng, Protocol: celeris.Auto}, h2Routes1796(want))
					h := dialH2Raw1796(t, addr, "/blob", true, 0, time.Millisecond)
					var shut <-chan error
					h.wholeThenEOF(t, want, func() { shut = shutdown1796(s, h2Budget1796) })
					_ = h.c.Close()
					<-shut
					stopped1796(t, done, 10*time.Second)
				}
			})
		})
	}
}

// TestH2ShutdownKeepsSendingDelivered1796: a client with a small receive
// buffer reads slowly and keeps sending PINGs, so the response is in the send
// queue, and bytes are on their way to the server, whenever it closes. It gets
// every byte and then a clean end. This is the repro that does not depend on
// timing: without the linger the close is answered with a reset.
//
// io_uring with SEND_ZC on closes only once the response is acknowledged (see
// TestLingerShutdownMidDownload1695), so its repro is the send-zc-off cell.
func TestH2ShutdownKeepsSendingDelivered1796(t *testing.T) {
	want := h2Pattern1796(4 << 20)
	for _, e := range h2Engines1796 {
		t.Run(e.name, func(t *testing.T) {
			type cell struct {
				path, name string
				zcOff      bool
			}
			cells := []cell{{"/blob", "blob", false}, {"/astream", "astream", false}}
			if e.eng != celeris.Epoll {
				cells = append(cells, cell{"/blob", "blob/send-zc-off", true}, cell{"/astream", "astream/send-zc-off", true})
			}
			for _, tc := range cells {
				t.Run(tc.name, func(t *testing.T) {
					if tc.zcOff {
						t.Setenv("CELERIS_IOURING_SEND_ZC", "0") // read once, when the engine is made
					}
					s, addr, done := start1796(t, celeris.Config{Engine: e.eng, Protocol: celeris.H2C}, h2Routes1796(want))
					// As in the 1695 test: io_uring's send drain holds the
					// worker, so its client reads more slowly.
					pace := time.Millisecond
					if e.eng == celeris.IOUring {
						pace = 8 * time.Millisecond
					}
					h := dialH2Raw1796(t, addr, tc.path, false, 16<<10, pace)
					var shut <-chan error
					stop := func() {}
					h.wholeThenEOF(t, want, func() {
						shut = shutdown1796(s, h2Budget1796)
						stop = h.pingEvery(20 * time.Millisecond)
					})
					stop()
					_ = h.c.Close()
					if err := <-shut; err != nil {
						t.Errorf("Shutdown: %v", err)
					}
					stopped1796(t, done, 10*time.Second)
				})
			}
		})
	}
}

// TestH2ShutdownBoundedByLinger1796: a client cannot hold the shutdown's
// linger. The body fits the kernel's send buffer, so the send drain ends at
// once and the conn is in the linger stage with its response still queued; the
// Shutdown budget is far larger than the linger's own bound, so the bound is
// what ends it. Each cell also checks that the client's conn ends and that no
// descriptor is left.
func TestH2ShutdownBoundedByLinger1796(t *testing.T) {
	want := h2Pattern1796(128 << 10)
	for _, e := range h2Engines1796 {
		t.Run(e.name, func(t *testing.T) {
			// With SEND_ZC the send drain waits for the client's
			// acknowledgement, and the stage is not reached.
			t.Setenv("CELERIS_IOURING_SEND_ZC", "0")
			// closingDrainFloor, the bound of a conn that makes no progress
			// when WriteTimeout is off.
			const floor = 5 * time.Second
			for _, tc := range []struct {
				name         string
				writeTimeout time.Duration
				budget       time.Duration // 0: context.Background
				reads        bool          // else never reads after its request
				floods       bool          // PINGs, as fast as the socket takes them
				min, max     time.Duration // Shutdown's start to Start's return
			}{
				{"reads-nothing", -1, h2Budget1796, false, false, floor - 500*time.Millisecond, floor + 3*time.Second},
				{"reads-nothing-keeps-sending", -1, h2Budget1796, false, true, floor - 500*time.Millisecond, floor + 3*time.Second},
				{"reads-nothing-write-timeout", 2 * time.Second, 0, false, false, 1500 * time.Millisecond, 4 * time.Second},
				{"reads-and-keeps-sending", -1, h2Budget1796, true, false, 0, 3 * time.Second},
				{"budget-before-the-bound", -1, time.Second, false, false, 0, 2500 * time.Millisecond},
			} {
				t.Run(tc.name, func(t *testing.T) {
					fds := openFDs1695(t)
					s, addr, done := start1796(t, celeris.Config{Engine: e.eng, Protocol: celeris.H2C,
						WriteTimeout: tc.writeTimeout, SocketSendBuf: 1 << 20}, h2Routes1796(want))
					rcvbuf := 16 << 10
					h := dialH2Raw1796(t, addr, "/blob", false, rcvbuf, 0)
					var start time.Time
					var shut <-chan error
					stop := func() {}
					begin := func() {
						start = time.Now()
						shut = shutdown1796(s, tc.budget)
					}
					if tc.reads {
						// Reads the response and the GOAWAY, and sends on,
						// never closing.
						var pings func()
						h.wholeThenEOF(t, want, func() {
							begin()
							pings = h.pingEvery(20 * time.Millisecond)
						})
						stop = pings
					} else {
						time.Sleep(200 * time.Millisecond) // the response reaches the kernel
						begin()
						if tc.floods {
							quit, stopped := make(chan struct{}), make(chan struct{})
							go func() {
								defer close(stopped)
								for {
									select {
									case <-quit:
										return
									default:
									}
									h.write(func(fr *http2.Framer) error {
										for range 1024 {
											if err := fr.WritePing(false, [8]byte{2}); err != nil {
												return err
											}
										}
										return nil
									})
									time.Sleep(5 * time.Millisecond)
								}
							}()
							stop = func() { close(quit); <-stopped }
						}
					}
					stopped1796(t, done, tc.max+5*time.Second)
					took := time.Since(start)
					stop()
					t.Logf("the engine stopped %v after Shutdown began", took.Round(time.Millisecond))
					if took < tc.min || took > tc.max {
						t.Errorf("the engine stopped %v after Shutdown began, want between %v and %v", took.Round(time.Millisecond), tc.min, tc.max)
					}
					// epoll lingers every HTTP/2 conn, so a client that stays
					// holds it lingerTime past the delivery.
					if tc.reads && e.eng == celeris.Epoll && took < 450*time.Millisecond {
						t.Errorf("the engine stopped after %v: the conn did not linger", took.Round(time.Millisecond))
					}
					<-shut
					_ = h.c.SetReadDeadline(time.Now().Add(5 * time.Second))
					if _, err := io.Copy(io.Discard, h.br); errors.Is(err, os.ErrDeadlineExceeded) {
						t.Errorf("the client's connection was still open after the engine stopped")
					}
					_ = h.c.Close()
					for deadline := time.Now().Add(5 * time.Second); openFDs1695(t) > fds; time.Sleep(20 * time.Millisecond) {
						if time.Now().After(deadline) {
							t.Fatalf("%d descriptors open after the shutdown, %d before", openFDs1695(t), fds)
						}
					}
				})
			}
		})
	}
}

// TestH2ShutdownStoppedReaderBounded1796: x/net's client that stops reading a
// large response does not hold Shutdown past its budget.
func TestH2ShutdownStoppedReaderBounded1796(t *testing.T) {
	want := h2Pattern1796(h2Body1796)
	for _, e := range h2Engines1796 {
		t.Run(e.name, func(t *testing.T) {
			for _, path := range []string{"/blob", "/astream"} {
				t.Run(path[1:], func(t *testing.T) {
					s, addr, done := start1796(t, celeris.Config{Engine: e.eng, Protocol: celeris.H2C}, h2Routes1796(want))
					tr := h2Transport1796(t, 0)
					ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
					defer cancel()
					resp := h2Get1796(ctx, t, tr, addr, path, want)
					defer func() { _ = resp.Body.Close(); tr.CloseIdleConnections() }() //nolint:staticcheck // SA1019: as above.
					time.Sleep(100 * time.Millisecond)                                  // the server fills what the windows allow
					const budget = time.Second
					start := time.Now()
					<-shutdown1796(s, budget)
					stopped1796(t, done, budget+5*time.Second)
					if took := time.Since(start); took > budget+1500*time.Millisecond {
						t.Errorf("the engine stopped %v after Shutdown began, with a %v budget", took, budget)
					}
				})
			}
		})
	}
}
