package implicithead1770test

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"sort"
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

// celeris#1770: the implicit 200 head. The clients and the cell type are copied
// from internal/swclose1766test/helpers_test.go (a test helper cannot be
// imported), changed for this package: a method for the h2 request, every field
// of an h2 response head recorded, a head-only read for HEAD, and a short read
// deadline (on main a Flush or HEAD cell is never answered).

// markNext1770 is the body of the control response ("/next") that follows every
// cell's response on the same connection.
const markNext1770 = "NEXT-MARK"

// readTimeout1770 bounds one response read.
const readTimeout1770 = 4 * time.Second

// cell1770 is one engine of the matrix.
type cell1770 struct {
	name   string
	engine celeris.EngineType
}

// callRes1770 is what one call returned.
type callRes1770 struct {
	name  string
	n     int
	err   error
	delta int64 // StreamWriter.BytesWritten after the call minus before it
	want  int   // for a Write: len(data)
	write bool
}

// result1770 is what a handler records when it is over.
type result1770 struct {
	calls []callRes1770
	fatal string
}

// rec1770 carries the handlers' results to the test.
type rec1770 struct{ results chan result1770 }

func newRec1770() *rec1770 { return &rec1770{results: make(chan result1770, 8)} }

// wait returns the result of the handler that ran last, or false after 10 s.
func (r *rec1770) wait() (result1770, bool) {
	select {
	case res := <-r.results:
		return res, true
	case <-time.After(10 * time.Second):
		return result1770{}, false
	}
}

// drain empties the channel (a result of an earlier cell that nobody read).
func (r *rec1770) drain() {
	for {
		select {
		case <-r.results:
		default:
			return
		}
	}
}

type server1770 struct {
	addr string
	rec  *rec1770
	cell cell1770
}

// startServer1770 starts a server of the cell's engine on a port the engine
// holds itself (nativetest.StartAddr, celeris#1653), and checks that it runs
// the engine the cell names. AsyncHandlers is on, so that a route marked Async
// runs on the h2 worker pool and an unmarked one runs inline.
func startServer1770(t *testing.T, cell cell1770, register func(s *celeris.Server, rec *rec1770)) *server1770 {
	t.Helper()
	rec := newRec1770()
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
	return &server1770{addr: r.Addr, rec: rec, cell: cell}
}

func (s *server1770) native() bool { return s.cell.engine != celeris.Std }

// ---- HTTP/1.1 client ----

type h1c1770 struct {
	tb   testing.TB
	conn net.Conn
	br   *bufio.Reader
}

func dialH1(tb testing.TB, addr string) *h1c1770 {
	tb.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		tb.Fatalf("dial: %v", err)
	}
	tb.Cleanup(func() { _ = conn.Close() })
	return &h1c1770{tb: tb, conn: conn, br: bufio.NewReader(conn)}
}

func (c *h1c1770) send(path string) { c.sendMethod("GET", path) }

func (c *h1c1770) sendMethod(method, path string) { c.sendWith(method, path, "") }

// sendWith sends a request with extra header lines, each ending in CRLF.
func (c *h1c1770) sendWith(method, path, extra string) {
	c.tb.Helper()
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if _, err := fmt.Fprintf(c.conn, "%s %s HTTP/1.1\r\nHost: implicithead1770\r\n%s\r\n", method, path, extra); err != nil {
		c.tb.Fatalf("send %s: %v", path, err)
	}
}

// h1resp1770 is one response, read byte by byte so that raw is exactly what was
// consumed from the connection.
type h1resp1770 struct {
	raw     []byte
	headLen int
	status  int
	hdr     map[string]string
	list    [][2]string // every header field in wire order, names lowercase
	chunked bool
	body    []byte
	err     error
}

func (r *h1resp1770) head() string {
	if r.headLen > len(r.raw) || r.headLen == 0 {
		return string(r.raw)
	}
	return string(r.raw[:r.headLen])
}

func (r *h1resp1770) tail() []byte {
	if r.headLen > len(r.raw) {
		return nil
	}
	return r.raw[r.headLen:]
}

// heads counts the status lines in the raw bytes of the response: a second head
// (a stray "HTTP/1.1 200" that a late head or an empty answer puts in the
// stream) shows as more than one.
func (r *h1resp1770) heads() int { return strings.Count(string(r.raw), "HTTP/1.1 ") }

// readResponse reads one response (chunked or content-length) from the
// connection and consumes nothing beyond it. With headOnly it stops after the
// head (a response to HEAD has no body, whatever its framing headers say).
func (c *h1c1770) readResponse(headOnly bool) (r h1resp1770) {
	_ = c.conn.SetReadDeadline(time.Now().Add(readTimeout1770))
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
		r.list = append(r.list, [2]string{strings.ToLower(k), strings.TrimSpace(v)})
	}
	r.headLen = len(r.raw)
	if headOnly {
		return r
	}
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

// short1770 is b as text, cut at 80 bytes.
func short1770(b []byte) string {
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

// checkH1Next sends the control request on the same connection and asserts that
// the first bytes after the first response's end are the control's own head,
// and that its response is whole (status 200, body markNext1770).
func checkH1Next(t *testing.T, c *h1c1770) {
	t.Helper()
	c.send("/next")
	_ = c.conn.SetReadDeadline(time.Now().Add(readTimeout1770))
	pk, err := c.br.Peek(12)
	if err != nil {
		t.Errorf("the next response did not start: %v; got %d bytes: %q", err, len(pk), pk)
		return
	}
	if string(pk) != "HTTP/1.1 200" {
		t.Errorf("the first bytes after the end of the response are not the next response's head: %q (hex %s)", pk, hex.EncodeToString(pk))
	}
	r := c.readResponse(false)
	if r.err != nil {
		t.Errorf("the next response on the same connection is not whole: %v; raw (hex of the first 120): %s", r.err, hex120(r.raw))
		return
	}
	if r.status != 200 || string(r.body) != markNext1770 {
		t.Errorf("the next response on the same connection is not the control's: status %d, body %q (want 200, %q); raw (hex of the first 120): %s", r.status, r.body, markNext1770, hex120(r.raw))
	}
}

// ---- HTTP/2 cleartext client ----

type frame1770 struct {
	typ    http2.FrameType
	flags  http2.Flags
	stream uint32
	length uint32
	data   []byte
	status string
	fields map[string]string // every field of a HEADERS block, names lowercase
	list   [][2]string       // the same, in wire order, with repeats
	code   http2.ErrCode
}

func (f frame1770) endStream() bool {
	return (f.typ == http2.FrameData || f.typ == http2.FrameHeaders) && f.flags&0x1 != 0
}

func (f frame1770) String() string {
	s := fmt.Sprintf("%s[flags=0x%02x", f.typ, uint8(f.flags))
	if f.endStream() {
		s += " END_STREAM"
	}
	s += fmt.Sprintf("] len=%d", f.length)
	if f.typ == http2.FrameHeaders && f.status != "" {
		s += " :status=" + f.status
		keys := make([]string, 0, len(f.fields))
		for k := range f.fields {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			s += " " + k + "=" + f.fields[k]
		}
	}
	if f.typ == http2.FrameRSTStream || f.typ == http2.FrameGoAway {
		s += " code=" + f.code.String()
	}
	return s
}

// h2c1770 is a raw h2c client of several streams on one connection that records
// every frame in arrival order. It credits the connection's and the stream's
// window for every DATA frame it receives.
type h2c1770 struct {
	tb   testing.TB
	conn net.Conn
	fr   *http2.Framer
	wmu  sync.Mutex
	enc  *hpack.Encoder
	hb   bytes.Buffer
	addr string

	mu     sync.Mutex
	frames []frame1770
	rerr   error
	done   chan struct{}
	pings  chan [8]byte

	dec    *hpack.Decoder
	status string
	fields map[string]string
	list   [][2]string
}

func dialH2(tb testing.TB, addr string) *h2c1770 {
	tb.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		tb.Fatalf("dial: %v", err)
	}
	c := &h2c1770{tb: tb, conn: conn, fr: http2.NewFramer(conn, conn), addr: addr, done: make(chan struct{}), pings: make(chan [8]byte, 8)}
	c.enc = hpack.NewEncoder(&c.hb)
	c.dec = hpack.NewDecoder(4096, func(hf hpack.HeaderField) {
		if hf.Name == ":status" {
			c.status = hf.Value
			return
		}
		if c.fields == nil {
			c.fields = map[string]string{}
		}
		c.fields[hf.Name] = hf.Value
		c.list = append(c.list, [2]string{hf.Name, hf.Value})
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
func (c *h2c1770) get(id uint32, path string) { c.request(id, "GET", path) }

// request sends a request of method on stream id, with END_STREAM.
func (c *h2c1770) request(id uint32, method, path string) { c.requestWith(id, method, path, nil) }

// requestWith is request with extra header fields.
func (c *h2c1770) requestWith(id uint32, method, path string, extra [][2]string) {
	c.tb.Helper()
	c.wmu.Lock()
	defer c.wmu.Unlock()
	c.hb.Reset()
	for _, f := range [][2]string{{":method", method}, {":scheme", "http"}, {":authority", c.addr}, {":path", path}} {
		if err := c.enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]}); err != nil {
			c.tb.Fatal(err)
		}
	}
	for _, f := range extra {
		if err := c.enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]}); err != nil {
			c.tb.Fatal(err)
		}
	}
	_ = c.conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	if err := c.fr.WriteHeaders(http2.HeadersFrameParam{StreamID: id, BlockFragment: c.hb.Bytes(), EndStream: true, EndHeaders: true}); err != nil {
		c.tb.Fatalf("request %s on stream %d: %v", path, id, err)
	}
}

func (c *h2c1770) read() {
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
		rec := frame1770{typ: h.Type, flags: h.Flags, stream: h.StreamID, length: h.Length}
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
			c.status, c.fields, c.list = "", nil, nil
			_, _ = c.dec.Write(f.HeaderBlockFragment())
			if f.HeadersEnded() {
				_ = c.dec.Close()
				rec.status, rec.fields, rec.list = c.status, c.fields, c.list
			}
		case *http2.ContinuationFrame:
			_, _ = c.dec.Write(f.HeaderBlockFragment())
			if f.HeadersEnded() {
				_ = c.dec.Close()
				rec.status, rec.fields, rec.list = c.status, c.fields, c.list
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

func (c *h2c1770) waitFor(d time.Duration, cond func() bool) bool {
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
func (c *h2c1770) waitEnded(id uint32, d time.Duration) bool {
	return c.waitFor(d, func() bool {
		for _, f := range c.frames {
			if f.stream == id && (f.endStream() || f.typ == http2.FrameRSTStream) {
				return true
			}
		}
		return false
	})
}

// ping sends a PING and waits for its ack.
func (c *h2c1770) ping(d time.Duration) bool {
	c.wmu.Lock()
	err := c.fr.WritePing(false, [8]byte{'i', 'h', '1', '7', '7', '0'})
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
func (c *h2c1770) settle(control uint32) bool {
	ok := c.waitEnded(control, readTimeout1770)
	if ok {
		ok = c.ping(readTimeout1770)
	}
	time.Sleep(50 * time.Millisecond)
	return ok
}

// stream returns the frames of stream id in arrival order, without
// WINDOW_UPDATE and PRIORITY.
func (c *h2c1770) stream(id uint32) []frame1770 {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []frame1770
	for _, f := range c.frames {
		if f.stream != id || f.typ == http2.FrameWindowUpdate || f.typ == http2.FramePriority {
			continue
		}
		out = append(out, f)
	}
	return out
}

// connIssues reports a GOAWAY or a read error of the connection.
func (c *h2c1770) connIssues() string {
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

func describe1770(fs []frame1770) string {
	parts := make([]string, len(fs))
	for i, f := range fs {
		parts[i] = f.String()
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
