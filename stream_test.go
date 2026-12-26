package celeris

import (
	"bytes"
	"context"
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
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// ---- from h2_late_streamwriter_904_test.go ----

// A StreamWriter used after its HTTP/2 stream ended (celeris#904, review of
// celeris#965). Context.Detach documents that on HTTP/2 the stream ends when
// the handler returns, detached or not, and the stream object goes back to a
// pool shared by every connection. A goroutine the handler started and that
// writes later must be refused: its bytes must not reach the wire of the
// connection it came from under another stream's ID, and above all not the
// client of whichever connection takes the pooled object next.
//
// These tests drive the real Context.StreamWriter through the in-memory HTTP/2
// engine (conn.ProcessH2), a handler per connection, so the writer is the one
// a user gets.

type lateH2 struct {
	t    *testing.T
	st   *conn.H2State
	ra   *routerAdapter
	mu   sync.Mutex
	wire bytes.Buffer
}

func (l *lateH2) write(b []byte) { l.mu.Lock(); l.wire.Write(b); l.mu.Unlock() }

func (l *lateH2) bytesWritten() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]byte(nil), l.wire.Bytes()...)
}

func (l *lateH2) drain() { l.st.DrainWriteQueue(l.write) }

func (l *lateH2) process(in []byte) {
	l.t.Helper()
	if err := conn.ProcessH2(context.Background(), in, l.st, l.ra, l.write, conn.H2Config{}); err != nil {
		l.t.Error(err)
	}
}

func lateFrames(t *testing.T, fn func(fr *http2.Framer, enc *hpack.Encoder, hb *bytes.Buffer)) []byte {
	t.Helper()
	var out, hb bytes.Buffer
	fr := http2.NewFramer(&out, nil)
	fn(fr, hpack.NewEncoder(&hb), &hb)
	return out.Bytes()
}

// newLateH2 opens a connection to srv and sends GET path on stream 1.
func newLateH2(t *testing.T, srv *Server, path string) *lateH2 {
	t.Helper()
	l := &lateH2{t: t, ra: &routerAdapter{server: srv}}
	l.st = conn.NewH2State(l.ra, conn.H2Config{}, l.write, nil)
	l.process(append([]byte(http2.ClientPreface), lateFrames(t, func(fr *http2.Framer, enc *hpack.Encoder, hb *bytes.Buffer) {
		_ = fr.WriteSettings()
		for _, hf := range []hpack.HeaderField{{Name: ":method", Value: "GET"}, {Name: ":scheme", Value: "http"}, {Name: ":authority", Value: "x"}, {Name: ":path", Value: path}} {
			_ = enc.WriteField(hf)
		}
		_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: hb.Bytes(), EndStream: true, EndHeaders: true})
	})...))
	l.waitPool()
	l.drain()
	return l
}

// request sends GET path on stream id of an open connection.
func (l *lateH2) request(id uint32, path string) {
	l.t.Helper()
	l.process(lateFrames(l.t, func(fr *http2.Framer, enc *hpack.Encoder, hb *bytes.Buffer) {
		for _, hf := range []hpack.HeaderField{{Name: ":method", Value: "GET"}, {Name: ":scheme", Value: "http"}, {Name: ":authority", Value: "x"}, {Name: ":path", Value: path}} {
			_ = enc.WriteField(hf)
		}
		_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: id, BlockFragment: hb.Bytes(), EndStream: true, EndHeaders: true})
	}))
	l.waitPool()
	l.drain()
}

// waitPool waits for the connection's pool handlers (an async route) to have
// returned and released their streams. A pool stream goes back to the stream
// pool when the event loop ends its next frame batch (celeris#951), so one
// PING is that batch here: without it the stream stays retired (cancelled, its
// request dropped, not reset), where a late call is refused by the cancelled
// flag whatever its use token says, and the next request cannot get the
// object, as it can on a live connection.
func (l *lateH2) waitPool() {
	l.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for l.st.PoolHandlersRunning() {
		if time.Now().After(deadline) {
			l.t.Fatal("pool handler did not finish")
		}
		time.Sleep(time.Millisecond)
	}
	l.process(lateFrames(l.t, func(fr *http2.Framer, _ *hpack.Encoder, _ *bytes.Buffer) {
		_ = fr.WritePing(false, [8]byte{})
	}))
}

// grant sends WINDOW_UPDATEs for stream 1 and the connection.
func (l *lateH2) grant(n uint32) {
	l.t.Helper()
	l.process(lateFrames(l.t, func(fr *http2.Framer, _ *hpack.Encoder, _ *bytes.Buffer) {
		_ = fr.WriteWindowUpdate(1, n)
		_ = fr.WriteWindowUpdate(0, n)
	}))
	l.drain()
}

type lateFrame struct {
	typ    http2.FrameType
	stream uint32
	flags  http2.Flags
	data   []byte
}

func lateParse(t *testing.T, b []byte) []lateFrame {
	t.Helper()
	fr := http2.NewFramer(nil, bytes.NewReader(b))
	var out []lateFrame
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Errorf("parsing the wire: %v", err)
			}
			return out
		}
		lf := lateFrame{typ: f.Header().Type, stream: f.Header().StreamID, flags: f.Header().Flags}
		if d, ok := f.(*http2.DataFrame); ok {
			lf.data = append([]byte(nil), d.Data()...)
		}
		out = append(out, lf)
	}
}

// lateServers returns the two routes under test: /sync (a handler on the event
// loop) and /async (a handler on the worker pool).
func lateServer(secretSW chan<- *StreamWriter, inject func()) *Server {
	srv := New(Config{})
	h := func(c *Context) error {
		sw := c.StreamWriter()
		if sw == nil {
			return errors.New("no StreamWriter")
		}
		if err := sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}}); err != nil {
			return err
		}
		secretSW <- sw // handed to a goroutine the handler "started"; the handler returns
		return nil
	}
	srv.GET("/sync", h)
	srv.GET("/async", h).Async()
	srv.GET("/hello", func(c *Context) error { return c.Blob(200, "text/plain", []byte("hello-b")) })
	// /inject runs the late calls while its own stream, likely the pooled
	// object conn A's writer holds, is the connection's live stream.
	srv.GET("/inject", func(c *Context) error {
		if inject != nil {
			inject()
		}
		return c.Blob(200, "text/plain", []byte("hello-3"))
	})
	return srv
}

// TestLateStreamWriterIsRefused904 is the regression test for the review's
// blocker: after the handler returned, Write, Close and WriteHeader return an
// error and put nothing on the connection, and nothing of them reaches the next
// connection that reuses the pooled stream object.
func TestLateStreamWriterIsRefused904(t *testing.T) {
	prev := runtime.GOMAXPROCS(1) // one P: streamPool's private slot hands the released stream back to the next NewStream
	defer runtime.GOMAXPROCS(prev)
	secret := bytes.Repeat([]byte("SECRET-of-conn-A;"), 64)
	for _, route := range []string{"/sync", "/async"} {
		t.Run(route[1:], func(t *testing.T) {
			const tries = 20
			leaks := 0
			for i := 0; i < tries; i++ {
				ch := make(chan *StreamWriter, 1)
				var swA *StreamWriter
				var injectErrs [3]error
				a := newLateH2(t, lateServer(ch, func() {
					_, injectErrs[0] = swA.Write(secret)
					injectErrs[1] = swA.Close()
					injectErrs[2] = swA.WriteHeader(200, nil)
				}), route)
				sw := <-ch
				swA = sw
				before := a.bytesWritten()

				// The detached goroutine's calls, after the handler returned.
				if _, err := sw.Write(secret); err == nil {
					t.Errorf("try %d: Write after the handler returned: nil error, want a refusal", i)
				}
				if err := sw.Close(); err == nil {
					t.Errorf("try %d: Close after the handler returned: nil error, want a refusal", i)
				}
				if err := sw.WriteHeader(200, nil); err == nil {
					t.Errorf("try %d: WriteHeader after the handler returned: nil error, want a refusal", i)
				}
				a.drain()
				if after := a.bytesWritten(); !bytes.Equal(after, before) {
					t.Errorf("try %d: the late calls put %d bytes on conn A's wire, want none: %v", i, len(after)-len(before), lateParse(t, after[len(before):]))
				}

				// Connection B first, whose stream is likely the very object conn A's
				// writer holds (conn A's own next stream would otherwise take it).
				b := newLateH2(t, lateServer(make(chan *StreamWriter, 1), nil), "/hello")
				b.grant(1 << 20)
				wire := b.bytesWritten()
				if bytes.Contains(wire, []byte("SECRET-of-conn-A")) {
					leaks++
				}
				var body []byte
				ended := false
				for _, f := range lateParse(t, wire) {
					if f.typ == http2.FrameData && f.stream == 1 {
						body = append(body, f.data...)
						ended = ended || f.flags.Has(http2.FlagDataEndStream)
					}
				}
				if string(body) != "hello-b" || !ended {
					t.Errorf("try %d: conn B's stream 1 body = %q (ended=%v), want %q ended", i, body, ended, "hello-b")
				}

				// Conn A's next request, stream 3, takes the pooled object conn A's
				// writer holds (same connection, same manager): the late calls, made
				// from inside its handler, must not touch it.
				a.request(3, "/inject")
				for j, err := range injectErrs {
					if err == nil {
						t.Errorf("try %d: late call %d made while stream 3 was live returned nil, want a refusal", i, j)
					}
				}
				var a3 []byte
				ended3 := false
				for _, f := range lateParse(t, a.bytesWritten()[len(before):]) {
					if f.stream == 3 && f.typ == http2.FrameData {
						a3 = append(a3, f.data...)
						ended3 = ended3 || f.flags.Has(http2.FlagDataEndStream)
					}
				}
				if string(a3) != "hello-3" || !ended3 {
					t.Errorf("try %d: conn A's stream 3 body = %q (ended=%v), want %q ended: the late calls reached the next stream of the same connection", i, a3, ended3, "hello-3")
				}
			}
			if leaks > 0 {
				t.Errorf("conn A's late StreamWriter bytes reached conn B's client in %d of %d tries", leaks, tries)
			}
		})
	}
}

// TestLateStreamWriterRaceWithRelease904: a goroutine that writes in a loop
// while the handler returns and its stream is released must see its writes
// refused once the stream is over, and the run must be race-free (the release
// resets the stream under the lock the writer takes).
func TestLateStreamWriterRaceWithRelease904(t *testing.T) {
	for _, route := range []string{"/sync", "/async"} {
		t.Run(route[1:], func(t *testing.T) {
			for i := 0; i < 20; i++ {
				ch := make(chan *StreamWriter, 1)
				srv := New(Config{})
				started := make(chan struct{})
				result := make(chan error, 1)
				h := func(c *Context) error {
					sw := c.StreamWriter()
					if err := sw.WriteHeader(200, nil); err != nil {
						return err
					}
					go func() {
						close(started)
						chunk := []byte("0123456789abcdef")
						deadline := time.Now().Add(5 * time.Second)
						for time.Now().Before(deadline) {
							if _, err := sw.Write(chunk); err != nil {
								result <- err
								return
							}
						}
						result <- nil
					}()
					<-started
					ch <- sw
					return nil
				}
				srv.GET("/sync", h)
				srv.GET("/async", h).Async()
				a := newLateH2(t, srv, route)
				select {
				case err := <-result:
					if err == nil {
						t.Fatalf("try %d: the writer was never refused after its stream ended", i)
					}
				case <-time.After(10 * time.Second):
					t.Fatalf("try %d: the writer neither finished nor was refused", i)
				}
				a.drain()
				<-ch
			}
		})
	}
}

// ---- from h2_late_taken_streamwriter_904_test.go ----

// A detached HTTP/2 Context used after its handler returned (celeris#904,
// round 2 of the review of celeris#965). The earlier tests cover a
// StreamWriter taken before the handler returned. These cover the calls that
// take the stream at call time: c.StreamWriter(), c.NoContent and the request
// getters of a Context that a goroutine of the handler holds. The pooled
// stream the Context points at may by then serve another connection's request,
// or another request of the same connection, and none of these calls may reach
// it: not its response (bytes, HEADERS), not its request (headers).

// lateSecretHeader is the request header conn B sends; a late c.Header on conn
// A's saved Context must not return it.
const lateSecretHeader = "x-b-secret"
const lateSecretValue = "conn-B-bearer-token"

// newLateH2Hdr is newLateH2 with extra request headers on stream 1.
func newLateH2Hdr(t *testing.T, srv *Server, path string, extra ...hpack.HeaderField) *lateH2 {
	t.Helper()
	l := &lateH2{t: t, ra: &routerAdapter{server: srv}}
	l.st = conn.NewH2State(l.ra, conn.H2Config{}, l.write, nil)
	l.process(append([]byte(http2.ClientPreface), lateFrames(t, func(fr *http2.Framer, enc *hpack.Encoder, hb *bytes.Buffer) {
		_ = fr.WriteSettings()
		hfs := []hpack.HeaderField{{Name: ":method", Value: "GET"}, {Name: ":scheme", Value: "http"}, {Name: ":authority", Value: "x"}, {Name: ":path", Value: path}}
		for _, hf := range append(hfs, extra...) {
			_ = enc.WriteField(hf)
		}
		_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: hb.Bytes(), EndStream: true, EndHeaders: true})
	})...))
	l.waitPool()
	l.drain()
	return l
}

// lateTake is what a goroutine of conn A's handler does when it takes its
// writer after the handler returned, then sends, ends and answers.
type lateTake struct {
	nilWriter bool
	errs      []error // NoContent, Blob, JSON, Redirect, Hijack, then the writer's WriteHeader, Write, Flush, Close: all must be refused
	hdr       string  // Header(lateSecretHeader): must be empty
	reqHdrs   int     // len(RequestHeaders()): must be 0
	wsHooks   bool    // UpgradeWebSocket or WSRawWriteFn reached an engine hook: must be false
}

var lateSecret = bytes.Repeat([]byte("SECRET-of-conn-A;"), 64)

func (lt *lateTake) run(saved *Context) {
	// The response methods first: taking a writer marks the Context written,
	// which would answer NoContent with ErrResponseWritten before it reached
	// the stream.
	lt.errs = append(lt.errs, saved.NoContent(204), saved.Blob(200, "text/plain", lateSecret), saved.JSON(200, map[string]string{"s": string(lateSecret)}), saved.Redirect(302, "/"+string(lateSecret)))
	_, herr := saved.Hijack()
	lt.errs = append(lt.errs, herr)
	sw := saved.StreamWriter()
	if sw == nil {
		lt.nilWriter = true
	} else {
		_, werr := sw.Write(lateSecret)
		lt.errs = append(lt.errs, sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}}), werr, sw.Flush(), sw.Close())
	}
	lt.hdr = saved.Header(lateSecretHeader)
	lt.reqHdrs = len(saved.RequestHeaders())
	lt.wsHooks = saved.UpgradeWebSocket(func([]byte) {}) || saved.WSRawWriteFn() != nil
}

// lateDetached returns a server whose three routes detach and hand the Context
// out (sync = on the event loop, async = on the worker pool).
func lateDetachedServer(saved *atomic.Pointer[Context]) *Server {
	srv := New(Config{})
	h := func(c *Context) error { _ = c.Detach(); saved.Store(c); return nil }
	srv.GET("/sync", h)
	srv.GET("/async", h).Async()
	return srv
}

// wireStream returns the DATA body of a stream, whether it carried
// END_STREAM, and how many HEADERS frames it had.
func wireStream(t *testing.T, wire []byte, id uint32) (body []byte, ended bool, headers int) {
	t.Helper()
	for _, f := range lateParse(t, wire) {
		if f.stream != id {
			continue
		}
		switch f.typ {
		case http2.FrameData:
			body = append(body, f.data...)
			ended = ended || f.flags.Has(http2.FlagDataEndStream)
		case http2.FrameHeaders:
			headers++
		}
	}
	return
}

// TestLateTakenStreamWriterOtherConn904: conn A's handler detaches and
// returns; conn B's request takes the pooled stream; A's Context then takes a
// StreamWriter and calls NoContent and Header, from conn B's handler (so B's
// stream is live and the pooled object is B's). Nothing of A reaches B's
// client, B's header is not readable through A's Context, and every write is
// refused. A is a sync and an async route, B the same: four combinations.
func TestLateTakenStreamWriterOtherConn904(t *testing.T) {
	prev := runtime.GOMAXPROCS(1) // one P: streamPool's private slot hands the released stream to the next NewStream
	defer runtime.GOMAXPROCS(prev)
	for _, combo := range [][2]string{{"/sync", "/hello"}, {"/async", "/hello"}, {"/sync", "/helloasync"}, {"/async", "/helloasync"}} {
		route, bpath := combo[0], combo[1]
		t.Run(route[1:]+"-B"+bpath[1:], func(t *testing.T) {
			const tries = 20
			var wireLeaks, bodyBad, refusedNot, hdrLeaks, nilWriters int
			for i := 0; i < tries; i++ {
				var saved atomic.Pointer[Context]
				_ = newLateH2(t, lateDetachedServer(&saved), route)
				ca := saved.Load()
				if ca == nil {
					t.Fatal("handler A did not run")
				}
				var lt lateTake
				srvB := New(Config{})
				hB := func(c *Context) error {
					lt.run(ca)
					return c.Blob(200, "text/plain", []byte("hello-b"))
				}
				srvB.GET("/hello", hB)
				srvB.GET("/helloasync", hB).Async()
				b := newLateH2Hdr(t, srvB, bpath, hpack.HeaderField{Name: lateSecretHeader, Value: lateSecretValue})
				b.grant(1 << 20)
				wire := b.bytesWritten()
				if bytes.Contains(wire, []byte("SECRET-of-conn-A")) {
					wireLeaks++
				}
				body, ended, hdrs := wireStream(t, wire, 1)
				if string(body) != "hello-b" || !ended || hdrs != 1 {
					bodyBad++
					if bodyBad == 1 {
						t.Errorf("try %d: conn B stream 1: body %q ended=%v HEADERS frames=%d, want %q ended, 1 HEADERS", i, body, ended, hdrs, "hello-b")
					}
				}
				if lt.nilWriter {
					nilWriters++
				}
				for _, err := range lt.errs {
					if err == nil {
						refusedNot++
					}
				}
				if lt.hdr != "" || lt.reqHdrs != 0 || lt.wsHooks {
					hdrLeaks++
				}
			}
			if wireLeaks+bodyBad+refusedNot+hdrLeaks+nilWriters > 0 {
				t.Errorf("tries=%d: A's late bytes on B's wire in %d; B's stream 1 damaged in %d; late calls that returned nil (want a refusal): %d; a nil StreamWriter in %d; A's Header()/RequestHeaders() read B's request, or a WebSocket hook was reachable, in %d",
					tries, wireLeaks, bodyBad, refusedNot, nilWriters, hdrLeaks)
			}
		})
	}
}

// TestLateTakenStreamWriterSameConn904: the same, but the next user of the
// pooled stream is conn A's own next request (stream 3), and the late calls
// are made from its handler.
func TestLateTakenStreamWriterSameConn904(t *testing.T) {
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)
	for _, route := range []string{"/sync", "/async"} {
		t.Run(route[1:], func(t *testing.T) {
			const tries = 20
			var wireLeaks, bodyBad, refusedNot, nilWriters, readLeaks int
			for i := 0; i < tries; i++ {
				var saved atomic.Pointer[Context]
				srv := lateDetachedServer(&saved)
				var lt lateTake
				srv.GET("/inject", func(c *Context) error {
					lt.run(saved.Load())
					return c.Blob(200, "text/plain", []byte("hello-3"))
				})
				a := newLateH2(t, srv, route)
				before := len(a.bytesWritten())
				a.request(3, "/inject")
				a.grant(1 << 20)
				wire := a.bytesWritten()[before:]
				if bytes.Contains(wire, []byte("SECRET-of-conn-A")) {
					wireLeaks++
				}
				body, ended, hdrs := wireStream(t, wire, 3)
				if string(body) != "hello-3" || !ended || hdrs != 1 {
					bodyBad++
					if bodyBad == 1 {
						t.Errorf("try %d: stream 3: body %q ended=%v HEADERS frames=%d, want %q ended, 1 HEADERS", i, body, ended, hdrs, "hello-3")
					}
				}
				if lt.nilWriter {
					nilWriters++
				}
				if lt.reqHdrs != 0 || lt.wsHooks {
					readLeaks++
				}
				for _, err := range lt.errs {
					if err == nil {
						refusedNot++
					}
				}
			}
			if wireLeaks+bodyBad+refusedNot+nilWriters+readLeaks > 0 {
				t.Errorf("tries=%d: A's late bytes on its next stream in %d; stream 3 damaged in %d; late calls that returned nil: %d; nil StreamWriter in %d; A's RequestHeaders() read stream 3's request, or a WebSocket hook was reachable, in %d", tries, wireLeaks, bodyBad, refusedNot, nilWriters, readLeaks)
			}
		})
	}
}

// TestLateTakenStreamWriterHeldStream904: the handler detaches and returns
// with DATA the peer's window has not taken; the stream is held until the peer
// grants window. The Context's late StreamWriter, taken now, must be refused
// like one taken before: it must not add bytes to what the held stream sends.
func TestLateTakenStreamWriterHeldStream904(t *testing.T) {
	var saved atomic.Pointer[Context]
	srv := New(Config{})
	srv.GET("/sync", func(c *Context) error {
		sw := c.StreamWriter()
		if err := sw.WriteHeader(200, nil); err != nil {
			return err
		}
		if _, err := sw.Write(bytes.Repeat([]byte("x"), 100000)); err != nil { // past the 65535-byte default window
			return err
		}
		_ = c.Detach()
		saved.Store(c)
		return nil
	})
	a := newLateH2(t, srv, "/sync")
	ca := saved.Load()
	if ca == nil {
		t.Fatal("handler did not run")
	}
	var lt lateTake
	lt.run(ca)
	if lt.nilWriter {
		t.Error("a nil StreamWriter")
	}
	for i, err := range lt.errs {
		if err == nil {
			t.Errorf("late call %d returned nil, want a refusal", i)
		}
	}
	a.grant(1 << 20)
	wire := a.bytesWritten()
	if bytes.Contains(wire, []byte("SECRET-of-conn-A")) {
		t.Error("the late writer's bytes were sent on the held stream")
	}
	body, _, _ := wireStream(t, wire, 1)
	if len(body) != 100000 {
		t.Errorf("the held stream sent %d body bytes, want exactly the 100000 the handler wrote", len(body))
	}
}

// TestDetachedStreamWriterTakenInHandler904: the writer a handler takes after
// Detach, while it still runs, is the live use: it sends the response. (The
// token the Context records at Detach must not refuse the handler's own
// writer.)
func TestDetachedStreamWriterTakenInHandler904(t *testing.T) {
	prev := runtime.GOMAXPROCS(1) // one P: the pooled stream warmed up below is the one the request takes
	defer runtime.GOMAXPROCS(prev)
	for _, route := range []string{"/sync", "/async"} {
		t.Run(route[1:], func(t *testing.T) {
			// A pooled stream whose use token is not zero: a Context that
			// recorded no token (zero) must not look live to this test.
			for i := 0; i < 3; i++ {
				stream.NewStream(1).Release()
			}
			srv := New(Config{})
			h := func(c *Context) error {
				done := c.Detach()
				defer done()
				sw := c.StreamWriter()
				if sw == nil {
					return errors.New("no StreamWriter")
				}
				if err := sw.WriteHeader(200, nil); err != nil {
					return err
				}
				if _, err := sw.Write([]byte("taken-after-detach")); err != nil {
					return err
				}
				return sw.Close()
			}
			srv.GET("/sync", h)
			srv.GET("/async", h).Async()
			a := newLateH2(t, srv, route)
			body, ended, hdrs := wireStream(t, a.bytesWritten(), 1)
			if string(body) != "taken-after-detach" || !ended || hdrs != 1 {
				t.Errorf("stream 1: body %q ended=%v HEADERS=%d, want %q ended, 1 HEADERS", body, ended, hdrs, "taken-after-detach")
			}
		})
	}
}

// TestStreamWriterOfReleasedContext904: a Context used after it was released
// (its stream is the read-only stand-in since celeris#1598) gives a writer
// that refuses, not a nil-pointer panic.
func TestStreamWriterOfReleasedContext904(t *testing.T) {
	s, _ := newTestStream("GET", "/")
	defer s.Release()
	c := acquireContext(s)
	releaseContext(c)
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("StreamWriter on a released Context panicked: %v", r)
		}
	}()
	sw := c.StreamWriter()
	if sw == nil {
		t.Fatal("StreamWriter on a released Context returned nil")
	}
	if _, err := sw.Write([]byte("x")); err == nil {
		t.Error("Write on the released Context's writer returned nil, want a refusal")
	}
	if err := sw.Close(); err == nil {
		t.Error("Close returned nil, want a refusal")
	}
}

// ---- from stream_context_836_test.go ----

// celeris#836 in the root package: an HTTP/2 request's c.Context() is the
// context of that request only, made when something asks for it.

// TestContextOfH2RequestEndsWithIt836: a context taken from c.Context() is
// cancelled once the request is over and stays cancelled when the stream it
// came from is reused, and a request that never asks for it gets none.
func TestContextOfH2RequestEndsWithIt836(t *testing.T) {
	s, _ := newTestStream("GET", "/836")
	c := acquireContext(s)
	if c.ctx != nil {
		t.Fatal("acquireContext set a context: an H2 request that never asks for one must not make one")
	}
	ctx := c.Context()
	if ctx.Err() != nil {
		t.Fatalf("c.Context().Err() = %v during the request, want nil", ctx.Err())
	}
	if c.Context() != ctx {
		t.Fatal("two c.Context() calls in one request returned different contexts")
	}
	releaseContext(c)
	s.Release()
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("c.Context().Err() = %v after the request, want context.Canceled", ctx.Err())
	}

	// The next request, likely on the same pooled Stream object.
	s2, _ := newTestStream("GET", "/836")
	defer s2.Release()
	c2 := acquireContext(s2)
	defer releaseContext(c2)
	if c2.Context() == ctx {
		t.Fatal("the next request got the previous request's context")
	}
	if c2.Context().Err() != nil {
		t.Fatalf("the next request's context: Err = %v, want nil", c2.Context().Err())
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("the previous request's context: Err = %v once the next request began, want context.Canceled", ctx.Err())
	}
}

// TestH1ContextIsSetWhenAcquired836: on HTTP/1 the request's context is
// context.Background(), stored when the Context is acquired, as it was
// before #836's fix. Context() must not read the stream for it: a detached
// handler (SSE, WebSocket) may call it while the engine releases the
// stream, which the race detector reports here.
func TestH1ContextIsSetWhenAcquired836(t *testing.T) {
	s := stream.NewH1Stream(1)
	s.Method, s.Path, s.Scheme, s.Authority = "GET", "/836", "http", "localhost"
	s.ResponseWriter = &mockResponseWriter{}
	c := acquireContext(s)
	if c.ctx != context.Background() {
		t.Fatalf("acquireContext on an HTTP/1 stream set ctx %v, want context.Background()", c.ctx)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			if c.Context() != context.Background() {
				t.Error("c.Context() on an HTTP/1 request is not context.Background()")
				return
			}
		}
	}()
	s.Release()
	<-done
	releaseContext(c)
}

// TestDetachedH2ContextIsItsRequests836: Detach keeps the Context past the
// handler, but on HTTP/2 the processor releases the stream when HandleStream
// returns all the same. A c.Context() called after that, from the goroutine
// the handler left running, is still the request's own context, cancelled
// with the request. It must not be made from the released stream: that
// context would be live, and it would belong to the pooled stream's next use.
func TestDetachedH2ContextIsItsRequests836(t *testing.T) {
	for _, askFirst := range []bool{true, false} {
		name := "asked-before-detach"
		if !askFirst {
			name = "first-asked-after-release"
		}
		t.Run(name, func(t *testing.T) {
			s, _ := newTestStream("GET", "/836")
			c := acquireContext(s)
			var early context.Context
			if askFirst {
				early = c.Context()
			}
			done := c.Detach()
			s.Release() // what the H2 processor does when HandleStream returns
			late := c.Context()
			if askFirst && late != early {
				t.Fatal("after the stream was released, c.Context() of the detached request is not the context it returned during the request")
			}
			if !errors.Is(late.Err(), context.Canceled) {
				t.Fatalf("after the stream was released, c.Context().Err() of the detached request = %v, want context.Canceled", late.Err())
			}

			// The next use, likely of the same pooled Stream object.
			s2, _ := newTestStream("GET", "/836")
			c2 := acquireContext(s2)
			if next := c2.Context(); next == late || next.Err() != nil {
				t.Fatalf("the next request's context: same as the detached one's: %v, Err = %v; want a live context of its own", next == late, next.Err())
			}
			if c.Context() != late || !errors.Is(late.Err(), context.Canceled) {
				t.Fatal("the detached request's context changed, or went live, once the next request began")
			}
			releaseContext(c2)
			s2.Release()
			done()
			releaseContext(c)
		})
	}
}

// BenchmarkDetachH2836 measures Detach on an HTTP/2 request whose handler
// has not asked for c.Context(): Detach keeps the request's context, which
// makes it (celeris#836).
func BenchmarkDetachH2836(b *testing.B) {
	b.ReportAllocs()
	for b.Loop() {
		s, _ := newTestStream("GET", "/836")
		c := acquireContext(s)
		done := c.Detach()
		s.Release()
		done()
		releaseContext(c)
	}
}

// BenchmarkHandleStreamContext836 is BenchmarkHandleStreamFull with a
// handler that asks for c.Context(), as logger, timeout, otel and cache do:
// on HTTP/2 that makes the request's context (celeris#836).
func BenchmarkHandleStreamContext836(b *testing.B) {
	srv := New(Config{})
	srv.Use(func(c *Context) error {
		_ = c.Context().Err()
		return c.Next()
	})
	srv.GET("/users/:id", func(c *Context) error {
		return c.String(200, "user-%s", c.Param("id"))
	})

	adapter := &routerAdapter{server: srv}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		st, _ := newTestStream("GET", "/users/42")
		_ = adapter.HandleStream(context.Background(), st)
		st.Release()
	}
}

// ---- from stream_waitdrain_test.go ----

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
	var protos http.Protocols
	protos.SetUnencryptedHTTP2(true)
	cl := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Protocols: &protos}}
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
		sw := endedStreamWriter(nil)
		if u := sw.Unsent(); u != 0 {
			t.Errorf("Unsent = %d, want 0", u)
		}
		if err := sw.WaitDrain(context.Background(), 0); !errors.Is(err, stream.ErrStreamEnded) {
			t.Errorf("WaitDrain = %v, want ErrStreamEnded", err)
		}
	})
}

// ---- from stream_waitdrain_trace_test.go ----

// What a paced WaitDrain test records while it runs, so that a failure explains
// itself: when the writer wrote, when the client read, how much the kernel had
// queued and what the socket buffers were (celeris#887). Nothing here is
// printed unless the test failed, and nothing here changes what the test does:
// every method is safe on a nil *wdTrace and only appends to bounded slices
// under one mutex. The parts that read the kernel are in
// stream_waitdrain_linux_test.go.

// wdTraceMax bounds each series; later samples only count in `dropped`.
const wdTraceMax = 8192

type wdWriteSample struct {
	at     time.Duration
	sent   int64
	unsent int
}

type wdReadSample struct {
	at  time.Duration
	got int64
}

// wdSockSample is one look at the connection pair, taken by the client when it
// had read `got` bytes. err names what could not be read; the other fields are
// then zero or -1.
type wdSockSample struct {
	at       time.Duration
	got      int64
	snd, rcv int    // client socket SO_SNDBUF and SO_RCVBUF, -1 when unread
	queues   string // the kernel's tx/rx queues of both ends, "" until read
	err      string

	srvPort, cliPort int // the ports of the pair, for the read of the queues
}

type wdTrace struct {
	start  time.Time
	expect int64 // size of the body, to place the socket samples; 0 samples none

	// writes is filled by the one writer goroutine without a lock, so that
	// recording does not slow the writer this test paces: the slice is made
	// whole up front, and nWrites publishes how much of it is filled.
	writes        []wdWriteSample
	nWrites       atomic.Int64
	writesDropped atomic.Int64

	mu          sync.Mutex
	reads       []wdReadSample
	socks       []wdSockSample
	dropped     int
	writerEnd   time.Duration
	writerEnded bool
	clientEnd   time.Duration
	clientEnded bool
	waits       int
	waitTotal   time.Duration
	nextMark    int // index into wdSockMarks of the next socket sample
}

// wdSockMarks are the fractions of the body (in eighths) at which the client
// looks at the sockets.
var wdSockMarks = []int64{1, 2, 4, 6, 7}

func newWdTrace(expect int64) *wdTrace {
	return &wdTrace{start: time.Now(), expect: expect, writes: make([]wdWriteSample, wdTraceMax)}
}

func (tr *wdTrace) now() time.Duration { return time.Since(tr.start) }

// written records one Write of the writer: the bytes written so far and what
// the engine reported unsent after it. Only the writer goroutine calls it. It
// takes no lock and allocates nothing.
func (tr *wdTrace) written(sent int64, unsent int) {
	if tr == nil {
		return
	}
	n := tr.nWrites.Load()
	if n >= int64(len(tr.writes)) {
		tr.writesDropped.Add(1)
		return
	}
	tr.writes[n] = wdWriteSample{tr.now(), sent, unsent}
	tr.nWrites.Store(n + 1)
}

// writerDone marks the end of the writer's loop (the first call counts).
func (tr *wdTrace) writerDone() {
	if tr == nil {
		return
	}
	at := tr.now()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if !tr.writerEnded {
		tr.writerEnded, tr.writerEnd = true, at
	}
}

// waited records one WaitDrain of the writer and how long it took.
func (tr *wdTrace) waited(d time.Duration) {
	if tr == nil {
		return
	}
	tr.mu.Lock()
	tr.waits++
	tr.waitTotal += d
	tr.mu.Unlock()
}

// clientRead records the client's running total after one Read.
func (tr *wdTrace) clientRead(got int64) {
	if tr == nil {
		return
	}
	at := tr.now()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.reads) >= wdTraceMax {
		tr.dropped++
		return
	}
	tr.reads = append(tr.reads, wdReadSample{at, got})
}

// clientDone marks the end of the client's read loop (the first call counts).
func (tr *wdTrace) clientDone() {
	if tr == nil {
		return
	}
	at := tr.now()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if !tr.clientEnded {
		tr.clientEnded, tr.clientEnd = true, at
	}
}

// sockDue reports whether the client, having read got bytes, should take the
// next socket sample, and moves to the one after it.
func (tr *wdTrace) sockDue(got int64) bool {
	if tr == nil || tr.expect <= 0 {
		return false
	}
	tr.mu.Lock()
	defer tr.mu.Unlock()
	if tr.nextMark >= len(wdSockMarks) || got < tr.expect*wdSockMarks[tr.nextMark]/8 {
		return false
	}
	for tr.nextMark < len(wdSockMarks) && got >= tr.expect*wdSockMarks[tr.nextMark]/8 {
		tr.nextMark++
	}
	return true
}

// sockSampled stores a sample and returns its index for sockQueues.
func (tr *wdTrace) sockSampled(s wdSockSample) int {
	if tr == nil {
		return -1
	}
	s.at = tr.now()
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.socks = append(tr.socks, s)
	return len(tr.socks) - 1
}

// sockQueues sets the kernel queues of sample i, read after the sample was
// taken (the read of /proc/net/tcp is made off the client's goroutine).
func (tr *wdTrace) sockQueues(i int, queues string) {
	if tr == nil || i < 0 {
		return
	}
	tr.mu.Lock()
	if i < len(tr.socks) {
		tr.socks[i].queues = queues
	}
	tr.mu.Unlock()
}

// report is the text printed when the test failed. extra (the kernel's
// settings, from the linux file) is appended as it is.
func (tr *wdTrace) report(name, extra string) string {
	var b strings.Builder
	tr.mu.Lock()
	defer tr.mu.Unlock()
	fmt.Fprintf(&b, "paced WaitDrain state (%s), times from the start of the request:\n", name)
	writes := tr.writes[:tr.nWrites.Load()]
	var writerFirst, writerLast time.Duration
	if n := len(writes); n > 0 {
		writerFirst, writerLast = writes[0].at, writes[n-1].at
		if tr.writerEnded {
			writerLast = tr.writerEnd
		}
	}
	if len(writes) == 0 {
		b.WriteString("  writer: wrote nothing\n")
	} else {
		var maxU int
		for _, w := range writes {
			maxU = max(maxU, w.unsent)
		}
		last := writes[len(writes)-1].sent
		first := "never"
		for i, w := range writes {
			if w.unsent > 0 {
				first = fmt.Sprintf("write %d of %d at %v, after %d KiB written", i+1, len(writes), w.at.Round(time.Millisecond), w.sent>>10)
				break
			}
		}
		fmt.Fprintf(&b, "  writer: unsent first above zero: %s\n", first)
		fmt.Fprintf(&b, "  writer: %d writes (%d KiB), first at %v, last at %v, elapsed %v (ended %v), %d WaitDrain calls (%v in them), max unsent %d KiB\n",
			len(writes), last>>10, writerFirst.Round(time.Millisecond), writerLast.Round(time.Millisecond),
			(writerLast - writerFirst).Round(time.Millisecond), tr.writerEnded, tr.waits, tr.waitTotal.Round(time.Millisecond), maxU>>10)
	}
	var total int64
	if n := len(tr.reads); n > 0 {
		total = tr.reads[n-1].got
	}
	fmt.Fprintf(&b, "  client: %d reads (%d KiB), elapsed %v (ended %v)\n", len(tr.reads), total>>10, tr.clientEnd.Round(time.Millisecond), tr.clientEnded)
	if dropped := tr.dropped + int(tr.writesDropped.Load()); dropped > 0 {
		fmt.Fprintf(&b, "  (%d samples past the bound of %d per series were not kept)\n", dropped, wdTraceMax)
	}
	if len(writes) > 0 {
		b.WriteString("  phases of the writer's elapsed time: bytes the writer had written and the client had read, KiB\n")
		for _, pct := range []int64{25, 50, 75, 100} {
			at := writerFirst + (writerLast-writerFirst)*time.Duration(pct)/100
			var sent int64
			var maxU int
			for _, w := range writes {
				if w.at > at {
					break
				}
				sent, maxU = w.sent, max(maxU, w.unsent)
			}
			var read int64
			for _, r := range tr.reads {
				if r.at > at {
					break
				}
				read = r.got
			}
			fmt.Fprintf(&b, "    %3d%% at %v: written %d, read by the client %d, difference %d, max unsent so far %d\n",
				pct, at.Round(time.Millisecond), sent>>10, read>>10, (sent-read)>>10, maxU>>10)
		}
	}
	if len(tr.socks) == 0 {
		b.WriteString("  socket samples: none taken\n")
	}
	for _, s := range tr.socks {
		if s.err != "" {
			fmt.Fprintf(&b, "  sockets at %v, client had read %d KiB: %s\n", s.at.Round(time.Millisecond), s.got>>10, s.err)
			continue
		}
		q := s.queues
		if q == "" {
			q = "(not read)"
		}
		fmt.Fprintf(&b, "  sockets at %v, client had read %d KiB: client SO_SNDBUF %d, SO_RCVBUF %d; kernel queues %s (server port %d, client port %d)\n",
			s.at.Round(time.Millisecond), s.got>>10, s.snd, s.rcv, q, s.srvPort, s.cliPort)
	}
	b.WriteString("  server-side socket options: not reachable from the test (the engine owns that fd); its kernel send queue is the server tx_queue above\n")
	b.WriteString(extra)
	return b.String()
}

// wdParseTCPQueues finds, in the text of /proc/net/tcp, the two rows of a
// connection between the server's port and the client's port, and returns
// "server tx_queue=a rx_queue=b, client tx_queue=c rx_queue=d" (bytes), or why
// it could not. Bounded by the text it is given.
func wdParseTCPQueues(text string, serverPort, clientPort int) string {
	sp := fmt.Sprintf(":%04X", serverPort)
	cp := fmt.Sprintf(":%04X", clientPort)
	var srv, cli string
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		local, remote := f[1], f[2]
		isSrv := strings.HasSuffix(local, sp) && strings.HasSuffix(remote, cp)
		isCli := strings.HasSuffix(local, cp) && strings.HasSuffix(remote, sp)
		if !isSrv && !isCli {
			continue
		}
		tx, rx, ok := strings.Cut(f[4], ":")
		if !ok {
			continue
		}
		txv, err1 := strconv.ParseUint(tx, 16, 64)
		rxv, err2 := strconv.ParseUint(rx, 16, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		switch {
		case isSrv:
			srv = fmt.Sprintf("tx_queue=%d rx_queue=%d", txv, rxv)
		case isCli:
			cli = fmt.Sprintf("tx_queue=%d rx_queue=%d", txv, rxv)
		}
	}
	if srv == "" || cli == "" {
		return fmt.Sprintf("(rows not both found: server %q, client %q)", srv, cli)
	}
	return "server " + srv + ", client " + cli
}

// The report a failed paced test prints: built here from a made-up run, so the
// text is exercised without waiting for a failure.
func TestWdTraceReportNamesPhasesSocketsAndQueues(t *testing.T) {
	tr := newWdTrace(8 << 20)
	tr.start = time.Now().Add(-10 * time.Second) // times in the report are from here; only the shape is checked
	// A nil trace is inert.
	var none *wdTrace
	none.written(1, 1)
	none.clientRead(1)
	none.writerDone()
	none.clientDone()
	none.waited(time.Second)
	none.sockSampled(wdSockSample{})
	none.sockQueues(0, "x")
	if none.sockDue(1 << 40) {
		t.Fatal("a nil trace asked for a socket sample")
	}
	for i := int64(1); i <= 8; i++ {
		tr.written(i<<20, int(i)<<17)
		tr.clientRead(i << 19)
	}
	tr.writerDone()
	tr.clientDone()
	tr.waited(3 * time.Millisecond)
	if tr.sockDue(1<<20 - 1) {
		t.Fatal("a sample was due before the first mark (an eighth of 8 MiB)")
	}
	if !tr.sockDue(1 << 20) {
		t.Fatal("the first mark was not due at an eighth of the body")
	}
	if tr.sockDue(1 << 20) {
		t.Fatal("the same mark was due twice")
	}
	if !tr.sockDue(2 << 20) {
		t.Fatal("the second mark was not due at a quarter of the body")
	}
	i := tr.sockSampled(wdSockSample{got: 2 << 20, snd: 2626560, rcv: 131072})
	if rep := tr.report("epoll", ""); !strings.Contains(rep, "kernel queues (not read)") {
		t.Fatalf("a sample whose queues are not read yet:\n%s", rep)
	}
	tr.sockQueues(i, "server tx_queue=1 rx_queue=0, client tx_queue=0 rx_queue=2")
	tr.sockSampled(wdSockSample{got: 4 << 20, err: "getsockopt: boom"})
	rep := tr.report("epoll", "  kernel: tcp_wmem 4096 16384 4194304\n")
	for _, want := range []string{
		"paced WaitDrain state (epoll)", "unsent first above zero: write 1 of 8", "writer: 8 writes (8192 KiB)", "1 WaitDrain calls", "max unsent 1024 KiB",
		"client: 8 reads (4096 KiB)", " 25% at ", " 50% at ", " 75% at ", "100% at ", "max unsent so far",
		"client SO_SNDBUF 2626560, SO_RCVBUF 131072; kernel queues server tx_queue=1 rx_queue=0, client tx_queue=0 rx_queue=2",
		"getsockopt: boom", "not reachable from the test", "kernel: tcp_wmem 4096 16384 4194304",
	} {
		if !strings.Contains(rep, want) {
			t.Fatalf("the report lacks %q:\n%s", want, rep)
		}
	}
	if empty := newWdTrace(0).report("x", ""); !strings.Contains(empty, "wrote nothing") || !strings.Contains(empty, "none taken") {
		t.Fatalf("report of a trace that saw nothing:\n%s", empty)
	}
	text := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:1F90 0100007F:C350 01 00000400:00000000 00:00000000 00000000     0        0 11 1 0 100 0 0 10 0\n" +
		"   1: 0100007F:C350 0100007F:1F90 01 00000000:00010000 00:00000000 00000000     0        0 12 1 0 100 0 0 10 0\n" +
		"   2: 0100007F:1F91 0100007F:C351 01 00000007:00000007 00:00000000 00000000     0        0 13 1 0 100 0 0 10 0\n"
	if got, want := wdParseTCPQueues(text, 0x1F90, 0xC350), "server tx_queue=1024 rx_queue=0, client tx_queue=0 rx_queue=65536"; got != want {
		t.Fatalf("queues = %q, want %q", got, want)
	}
	if got := wdParseTCPQueues(text, 0x1F90, 0x1234); !strings.HasPrefix(got, "(rows not both found") {
		t.Fatalf("queues of a pair that is not there = %q", got)
	}
}
