package swclose1766test

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// celeris#1766: what a StreamWriter does after a successful Close.
//
// The handlers of the cells (cells_test.go) take Context.StreamWriter,
// WriteHeader(200), Write("first"), Close, then make the cell's late calls, and
// record what each returned. The clients read the exact bytes (HTTP/1.1) or
// every frame (h2c). The wire assertions do not depend on what the fix does
// with a late call: the response is one head, "first", one end, and nothing
// after it, and a next request on the same connection is answered whole.

// markNext1766 is the body of the control response ("/next") that follows every
// cell's response on the same connection. A stray head that a late WriteHeader
// puts after the first response's end is a valid-looking "HTTP/1.1 200", so the
// control carries a body no stray response has.
const markNext1766 = "NEXT-MARK"

// cell1766 is one engine of the matrix. The routes are all Async (AsyncHandlers
// true and Route.Async): the handler runs on a goroutine (the h2 worker pool),
// where a Write on h2 blocks for the peer's window. Inline dispatch is not
// covered.
type cell1766 struct {
	name   string
	engine celeris.EngineType
}

// callRes1766 is what one late call returned.
type callRes1766 struct {
	name    string
	n       int
	err     error
	delta   int64 // StreamWriter.BytesWritten after the call minus before it
	wantN   int   // for a Write: len(data); the call must return it and count it
	isWrite bool
	ended   bool // WriteHeader after Close: the call must return celeris.ErrStreamEnded
	absent  bool // a writer the handler asked for and did not get
	drain   bool // WaitDrain after Close: it must answer what it answered before Close
}

// result1766 is what a handler records and sends when it is over.
type result1766 struct {
	calls       []callRes1766
	fatal       string // the handler's own failure before the late calls
	drainBefore error  // WaitDrain before the Close (the waitdrain cells)
}

// rec1766 carries the handlers' results to the test.
type rec1766 struct{ results chan result1766 }

func newRec1766() *rec1766 { return &rec1766{results: make(chan result1766, 8)} }

// wait returns the result of the handler that ran last, or false after 10 s.
func (r *rec1766) wait() (result1766, bool) {
	select {
	case res := <-r.results:
		return res, true
	case <-time.After(10 * time.Second):
		return result1766{}, false
	}
}

// drain empties the channel (a result of an earlier cell that nobody read).
func (r *rec1766) drain() {
	for {
		select {
		case <-r.results:
		default:
			return
		}
	}
}

type server1766 struct {
	addr string
	rec  *rec1766
	cell cell1766
}

// startServer1766 starts a server of the cell's engine on a port the engine
// holds itself (nativetest.StartAddr, celeris#1653), and checks that it runs
// the engine the cell names.
func startServer1766(t *testing.T, cell cell1766, register func(s *celeris.Server, rec *rec1766)) *server1766 {
	t.Helper()
	rec := newRec1766()
	r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
		s := celeris.New(celeris.Config{
			Engine:          cell.engine,
			Addr:            addr,
			AsyncHandlers:   true,
			WriteTimeout:    10 * time.Second,
			ShutdownTimeout: 2 * time.Second,
		})
		register(s, rec)
		return s
	}, nativetest.Options[*celeris.Server]{})
	if info := r.Server.EngineInfo(); info == nil || info.Type != cell.engine {
		t.Fatalf("the server for %s runs %+v", cell.name, info)
	}
	return &server1766{addr: r.Addr, rec: rec, cell: cell}
}

func (s *server1766) native() bool { return s.cell.engine != celeris.Std }

// ---- HTTP/1.1 client ----

type h1c1766 struct {
	tb   testing.TB
	conn net.Conn
	br   *bufio.Reader
}

func dialH1(tb testing.TB, addr string) *h1c1766 {
	tb.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		tb.Fatalf("dial: %v", err)
	}
	tb.Cleanup(func() { _ = conn.Close() })
	return &h1c1766{tb: tb, conn: conn, br: bufio.NewReader(conn)}
}

func (c *h1c1766) send(path string) { c.sendMethod("GET", path) }

func (c *h1c1766) sendMethod(method, path string) {
	c.tb.Helper()
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(c.conn, "%s %s HTTP/1.1\r\nHost: swclose1766\r\n\r\n", method, path); err != nil {
		c.tb.Fatalf("send %s: %v", path, err)
	}
}

// h1resp1766 is one response, read byte by byte so that raw is exactly what was
// consumed from the connection.
type h1resp1766 struct {
	raw     []byte
	headLen int
	status  int
	hdr     map[string]string
	chunked bool
	body    []byte
	err     error
}

func (r *h1resp1766) tail() []byte {
	if r.headLen > len(r.raw) {
		return nil
	}
	return r.raw[r.headLen:]
}

// readResponse reads one response (chunked or content-length) from the
// connection and consumes nothing beyond it.
func (c *h1c1766) readResponse() (r h1resp1766) {
	_ = c.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	line := func() (string, bool) {
		s, err := c.br.ReadString('\n')
		r.raw = append(r.raw, s...)
		if err != nil {
			r.err = fmt.Errorf("read: %w", err)
			return s, false
		}
		return s, true
	}
	st, ok := line()
	if !ok {
		return r
	}
	f := strings.SplitN(strings.TrimRight(st, "\r\n"), " ", 3)
	if len(f) < 2 || !strings.HasPrefix(f[0], "HTTP/1.") {
		r.err = fmt.Errorf("not a status line: %q", st)
		return r
	}
	r.status, _ = strconv.Atoi(f[1])
	r.hdr = map[string]string{}
	for {
		l, ok := line()
		if !ok {
			return r
		}
		if l == "\r\n" {
			break
		}
		k, v, found := strings.Cut(l, ":")
		if !found {
			r.err = fmt.Errorf("not a header line: %q", l)
			return r
		}
		r.hdr[strings.ToLower(k)] = strings.TrimSpace(v)
	}
	r.headLen = len(r.raw)
	switch {
	case strings.Contains(strings.ToLower(r.hdr["transfer-encoding"]), "chunked"):
		r.chunked = true
		for {
			l, ok := line()
			if !ok {
				return r
			}
			sz := strings.TrimSpace(l)
			if i := strings.IndexByte(sz, ';'); i >= 0 {
				sz = sz[:i]
			}
			n, err := strconv.ParseUint(sz, 16, 32)
			if err != nil || n > 1<<24 {
				r.err = fmt.Errorf("bad chunk size line %q", l)
				return r
			}
			if n == 0 {
				for {
					l, ok := line()
					if !ok {
						return r
					}
					if l == "\r\n" {
						return r
					}
				}
			}
			buf := make([]byte, n+2)
			got, err := io.ReadFull(c.br, buf)
			r.raw = append(r.raw, buf[:got]...)
			if err != nil {
				r.err = fmt.Errorf("read chunk: %w", err)
				return r
			}
			if string(buf[n:]) != "\r\n" {
				r.err = fmt.Errorf("chunk of %d bytes is not followed by CRLF", n)
				return r
			}
			r.body = append(r.body, buf[:n]...)
		}
	case r.hdr["content-length"] != "":
		n, err := strconv.Atoi(r.hdr["content-length"])
		if err != nil || n < 0 || n > 1<<24 {
			r.err = fmt.Errorf("bad content-length %q", r.hdr["content-length"])
			return r
		}
		buf := make([]byte, n)
		got, err := io.ReadFull(c.br, buf)
		r.raw = append(r.raw, buf[:got]...)
		r.body = buf[:got]
		if err != nil {
			r.err = fmt.Errorf("read body: %w", err)
		}
		return r
	default:
		r.err = errors.New("the response has neither chunked nor content-length framing")
		return r
	}
}

// short1766 is b as text, cut at 80 bytes (a late Write of 1 MiB would
// otherwise print the whole of it).
func short1766(b []byte) string {
	if len(b) > 80 {
		return fmt.Sprintf("%q... (%d bytes)", b[:80], len(b))
	}
	return fmt.Sprintf("%q", b)
}

func hex120(b []byte) string {
	if len(b) > 120 {
		b = b[:120]
	}
	return hex.EncodeToString(b)
}

// checkH1First asserts the wire of the first response of a cell: one head, a
// body of exactly "first", and its end. On the native engines the chunked body
// is exactly the bytes "5\r\nfirst\r\n0\r\n\r\n" (one chunk, one terminator);
// std's net/http may frame it by content-length when nothing was flushed, so
// there only the decoded body is asserted.
func checkH1First(t *testing.T, srv *server1766, r h1resp1766) {
	t.Helper()
	if r.err != nil {
		t.Errorf("the first response is not a whole response: %v; raw (%d bytes, hex of the first 120): %s", r.err, len(r.raw), hex120(r.raw))
		return
	}
	if r.status != 200 {
		t.Errorf("status %d, want 200", r.status)
	}
	if string(r.body) != "first" {
		t.Errorf("body %s, want %q (late bytes in the response: a call after Close reached the wire)", short1766(r.body), "first")
	}
	if srv.native() {
		if !r.chunked {
			t.Errorf("not chunked: headers %v", r.hdr)
		}
		if got, want := string(r.tail()), "5\r\nfirst\r\n0\r\n\r\n"; got != want {
			t.Errorf("chunked body bytes %q, want %q (one chunk and the single terminator)", got, want)
		}
	}
}

// checkH1Next sends the control request on the same connection and asserts that
// the first bytes after the first response's end are the control's own head,
// and that its response is whole (status 200, body markNext1766).
func checkH1Next(t *testing.T, c *h1c1766) {
	t.Helper()
	c.send("/next")
	_ = c.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	pk, err := c.br.Peek(12)
	if err != nil {
		t.Errorf("the next response did not start: %v; got %d bytes: %q", err, len(pk), pk)
		return
	}
	if string(pk) != "HTTP/1.1 200" {
		t.Errorf("the first bytes after the end of the response are not the next response's head: %q (hex %s)", pk, hex.EncodeToString(pk))
	}
	r := c.readResponse()
	if r.err != nil {
		t.Errorf("the next response on the same connection is not whole: %v; raw (hex of the first 120): %s", r.err, hex120(r.raw))
		return
	}
	if r.status != 200 || string(r.body) != markNext1766 {
		t.Errorf("the next response on the same connection is not the control's: status %d, body %q (want 200, %q); raw (hex of the first 120): %s", r.status, r.body, markNext1766, hex120(r.raw))
	}
}

// ---- HTTP/2 cleartext client ----

type frame1766 struct {
	typ    http2.FrameType
	flags  http2.Flags
	stream uint32
	length uint32
	data   []byte
	status string
	code   http2.ErrCode
}

func (f frame1766) endStream() bool {
	return (f.typ == http2.FrameData || f.typ == http2.FrameHeaders) && f.flags&0x1 != 0
}

func (f frame1766) String() string {
	s := fmt.Sprintf("%s[flags=0x%02x", f.typ, uint8(f.flags))
	if f.endStream() {
		s += " END_STREAM"
	}
	s += fmt.Sprintf("] len=%d", f.length)
	if f.typ == http2.FrameHeaders && f.status != "" {
		s += " :status=" + f.status
	}
	if f.typ == http2.FrameRSTStream || f.typ == http2.FrameGoAway {
		s += " code=" + f.code.String()
	}
	return s
}

// h2c1766 is a raw h2c client of several streams on one connection that records
// every frame in arrival order. It credits the connection's and the stream's
// window for every DATA frame it receives, END_STREAM or not (a WINDOW_UPDATE on
// an ended stream is no error, RFC 9113 6.9), so a late Write of more than a
// window is neither held back nor left buffered on the server.
type h2c1766 struct {
	tb   testing.TB
	conn net.Conn
	fr   *http2.Framer
	wmu  sync.Mutex
	enc  *hpack.Encoder
	hb   bytes.Buffer
	addr string

	mu     sync.Mutex
	frames []frame1766
	rerr   error
	done   chan struct{}
	pings  chan [8]byte

	dec    *hpack.Decoder
	status string
}

func dialH2(tb testing.TB, addr string) *h2c1766 {
	tb.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		tb.Fatalf("dial: %v", err)
	}
	c := &h2c1766{tb: tb, conn: conn, fr: http2.NewFramer(conn, conn), addr: addr, done: make(chan struct{}), pings: make(chan [8]byte, 8)}
	c.enc = hpack.NewEncoder(&c.hb)
	c.dec = hpack.NewDecoder(4096, func(hf hpack.HeaderField) {
		if hf.Name == ":status" {
			c.status = hf.Value
		}
	})
	tb.Cleanup(func() {
		_ = conn.Close()
		<-c.done
	})
	_ = conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if _, err := conn.Write([]byte(http2.ClientPreface)); err != nil {
		tb.Fatalf("preface: %v", err)
	}
	if err := c.fr.WriteSettings(); err != nil {
		tb.Fatalf("settings: %v", err)
	}
	_ = conn.SetWriteDeadline(time.Time{})
	go c.read()
	return c
}

// get sends a GET of path on stream id (odd, increasing), with END_STREAM.
func (c *h2c1766) get(id uint32, path string) {
	c.tb.Helper()
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.hb.Reset()
	for _, f := range [][2]string{{":method", "GET"}, {":scheme", "http"}, {":authority", c.addr}, {":path", path}} {
		if err := c.enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]}); err != nil {
			c.tb.Fatal(err)
		}
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := c.fr.WriteHeaders(http2.HeadersFrameParam{StreamID: id, BlockFragment: c.hb.Bytes(), EndStream: true, EndHeaders: true}); err != nil {
		c.tb.Fatalf("request %s on stream %d: %v", path, id, err)
	}
}

func (c *h2c1766) read() {
	defer close(c.done)
	for {
		f, err := c.fr.ReadFrame()
		if err != nil {
			c.mu.Lock()
			c.rerr = err
			c.mu.Unlock()
			return
		}
		h := f.Header()
		rec := frame1766{typ: h.Type, flags: h.Flags, stream: h.StreamID, length: h.Length}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				c.wmu.Lock()
				_ = c.fr.WriteSettingsAck()
				c.wmu.Unlock()
			}
		case *http2.PingFrame:
			if f.IsAck() {
				select {
				case c.pings <- f.Data:
				default:
				}
			} else {
				c.wmu.Lock()
				_ = c.fr.WritePing(true, f.Data)
				c.wmu.Unlock()
			}
		case *http2.DataFrame:
			rec.data = append([]byte(nil), f.Data()...)
			if h.Length > 0 && h.StreamID != 0 {
				c.wmu.Lock()
				_ = c.fr.WriteWindowUpdate(0, h.Length)
				_ = c.fr.WriteWindowUpdate(h.StreamID, h.Length)
				c.wmu.Unlock()
			}
		case *http2.HeadersFrame:
			c.status = ""
			_, _ = c.dec.Write(f.HeaderBlockFragment())
			if f.HeadersEnded() {
				_ = c.dec.Close()
				rec.status = c.status
			}
		case *http2.ContinuationFrame:
			_, _ = c.dec.Write(f.HeaderBlockFragment())
			if f.HeadersEnded() {
				_ = c.dec.Close()
				rec.status = c.status
			}
		case *http2.RSTStreamFrame:
			rec.code = f.ErrCode
		case *http2.GoAwayFrame:
			rec.code = f.ErrCode
		}
		c.mu.Lock()
		c.frames = append(c.frames, rec)
		c.mu.Unlock()
	}
}

func (c *h2c1766) waitFor(d time.Duration, cond func() bool) bool {
	for deadline := time.Now().Add(d); ; time.Sleep(time.Millisecond) {
		c.mu.Lock()
		ok := cond()
		c.mu.Unlock()
		if ok {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
	}
}

// waitEnded waits for END_STREAM (or RST_STREAM) of stream id.
func (c *h2c1766) waitEnded(id uint32, d time.Duration) bool {
	return c.waitFor(d, func() bool {
		for _, f := range c.frames {
			if f.stream == id && (f.endStream() || f.typ == http2.FrameRSTStream) {
				return true
			}
		}
		return false
	})
}

// ping sends a PING and waits for its ack: what the server queued before it
// has been read (the connection's frames are written in order, but a stream's
// frames and the PING's go through different queues, so a short quiet read
// follows in settle).
func (c *h2c1766) ping(d time.Duration) bool {
	c.wmu.Lock()
	err := c.fr.WritePing(false, [8]byte{'s', 'w', '1', '7', '6', '6'})
	c.wmu.Unlock()
	if err != nil {
		return false
	}
	select {
	case <-c.pings:
		return true
	case <-time.After(d):
		return false
	}
}

// settle waits for the control stream and a PING round trip, then for a short
// quiet window in which a late frame of an earlier stream would still arrive.
func (c *h2c1766) settle(control uint32) bool {
	ok := c.waitEnded(control, 10*time.Second)
	if ok {
		ok = c.ping(5 * time.Second)
	}
	time.Sleep(50 * time.Millisecond)
	return ok
}

// stream returns the frames of stream id in arrival order, without
// WINDOW_UPDATE and PRIORITY (which may follow END_STREAM).
func (c *h2c1766) stream(id uint32) []frame1766 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []frame1766
	for _, f := range c.frames {
		if f.stream != id || f.typ == http2.FrameWindowUpdate || f.typ == http2.FramePriority {
			continue
		}
		out = append(out, f)
	}
	return out
}

// connIssues reports a GOAWAY or a read error of the connection.
func (c *h2c1766) connIssues() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var s []string
	for _, f := range c.frames {
		if f.typ == http2.FrameGoAway {
			s = append(s, f.String())
		}
	}
	if c.rerr != nil && !errors.Is(c.rerr, net.ErrClosed) {
		s = append(s, "read: "+c.rerr.Error())
	}
	return strings.Join(s, "; ")
}

func describe1766(fs []frame1766) string {
	parts := make([]string, len(fs))
	for i, f := range fs {
		parts[i] = f.String()
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

// checkH2Whole asserts the frames of one stream: one HEADERS (first, :status
// 200), DATA that adds up to want, END_STREAM exactly once and on the last
// frame, no frame after it, no RST_STREAM.
func checkH2Whole(t *testing.T, id uint32, fs []frame1766, want string) {
	t.Helper()
	var heads, ends, rsts, other int
	var body []byte
	endAt := -1
	for i, f := range fs {
		switch f.typ {
		case http2.FrameHeaders:
			heads++
			if heads == 1 && f.status != "200" {
				t.Errorf("stream %d: :status %q, want 200", id, f.status)
			}
		case http2.FrameData:
			body = append(body, f.data...)
		case http2.FrameRSTStream:
			rsts++
		default:
			other++
		}
		if f.endStream() {
			ends++
			if endAt < 0 {
				endAt = i
			}
		}
	}
	if len(fs) == 0 || fs[0].typ != http2.FrameHeaders || heads != 1 {
		t.Errorf("stream %d: want exactly one HEADERS, first; got %d HEADERS: %s", id, heads, describe1766(fs))
	}
	if string(body) != want {
		t.Errorf("stream %d: DATA adds up to %s, want %q: %s", id, short1766(body), want, describe1766(fs))
	}
	if ends != 1 || endAt != len(fs)-1 {
		t.Errorf("stream %d: want END_STREAM once and on the last frame, got %d END_STREAM (first at %d of %d frames): %s", id, ends, endAt, len(fs), describe1766(fs))
	}
	if rsts != 0 {
		t.Errorf("stream %d: %d RST_STREAM: %s", id, rsts, describe1766(fs))
	}
	if other != 0 {
		t.Errorf("stream %d: %d frames of another type: %s", id, other, describe1766(fs))
	}
}
