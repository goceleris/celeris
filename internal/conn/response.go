package conn

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/bits"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/protocol/h2/frame"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"

	"golang.org/x/net/http2"
)

// cachedDatePtr holds the pre-formatted HTTP Date header line, updated every second.
// Using atomic.Pointer avoids the type assertion cost of atomic.Value (P6).
var cachedDatePtr atomic.Pointer[[]byte]

// cachedStatus200DatePtr holds "HTTP/1.1 200 OK\r\ndate: <HTTP-date>\r\n" fused into
// a single cached block, updated every second alongside cachedDatePtr. For 200 OK
// responses (95%+ of API traffic), this replaces two separate appends with one.
var cachedStatus200DatePtr atomic.Pointer[[]byte]

// cachedStatus200DateCT* hold the further-fused
// "HTTP/1.1 200 OK\r\ndate: ...\r\ncontent-type: <ct>\r\n" block for the
// most common content types served by API benchmarks. Lets WriteResponse's
// fast path collapse three appends (status+date, content-type, then
// content-length+body) into two — the cached fused block + content-length.
var (
	cachedStatus200DateCTJSONPtr  atomic.Pointer[[]byte]
	cachedStatus200DateCTPlainPtr atomic.Pointer[[]byte]
	cachedStatus200DateCTHTMLPtr  atomic.Pointer[[]byte]
	cachedStatus200DateCTXMLPtr   atomic.Pointer[[]byte]
	cachedStatus200DateCTOctetPtr atomic.Pointer[[]byte]
)

func init() {
	updateCachedDate()
	go func() {
		ticker := time.NewTicker(1 * time.Second)
		for range ticker.C {
			updateCachedDate()
		}
	}()
}

func updateCachedDate() {
	now := time.Now().UTC()
	var buf [64]byte
	b := buf[:0]
	b = append(b, "date: "...)
	b = now.AppendFormat(b, http.TimeFormat) // ends in GMT (RFC 9110 section 5.6.7); now is UTC
	b = append(b, "\r\n"...)
	cp := make([]byte, len(b))
	copy(cp, b)
	cachedDatePtr.Store(&cp)
	updateCachedH2Date(string(cp[len("date: ") : len(cp)-len("\r\n")]))

	// Fused "HTTP/1.1 200 OK\r\ndate: ...\r\n" block.
	var buf2 [96]byte
	b2 := buf2[:0]
	b2 = append(b2, statusLine200...)
	b2 = append(b2, cp...)
	cp2 := make([]byte, len(b2))
	copy(cp2, b2)
	cachedStatus200DatePtr.Store(&cp2)

	// Further-fused 200+date+content-type blocks for the common 5
	// content types. One allocation each, swapped atomically every second.
	storeFusedCT := func(target *atomic.Pointer[[]byte], ctLine []byte) {
		var bb [192]byte
		b := bb[:0]
		b = append(b, cp2...)
		b = append(b, ctLine...)
		out := make([]byte, len(b))
		copy(out, b)
		target.Store(&out)
	}
	storeFusedCT(&cachedStatus200DateCTJSONPtr, ctJSON)
	storeFusedCT(&cachedStatus200DateCTPlainPtr, ctPlain)
	storeFusedCT(&cachedStatus200DateCTHTMLPtr, ctHTML)
	storeFusedCT(&cachedStatus200DateCTXMLPtr, ctXML)
	storeFusedCT(&cachedStatus200DateCTOctetPtr, ctOctet)
}

func appendCachedDate(buf []byte) []byte {
	if p := cachedDatePtr.Load(); p != nil {
		return append(buf, (*p)...)
	}
	buf = append(buf, "date: "...)
	buf = time.Now().UTC().AppendFormat(buf, http.TimeFormat)
	return append(buf, crlf...)
}

// isDateName reports whether name is "date" in any case: a caller's names reach
// the HTTP/1.1 writers as given (StreamWriter.WriteHeader, SetResponseHeaders).
// The length is compared first, so a name of another length costs that compare.
func isDateName(name string) bool {
	return len(name) == len("date") && load32LE(name, 0)|0x20202020 == 'd'|'a'<<8|'t'<<16|'e'<<24
}

// oneLength is the list WriteResponse writes a head from when headers names
// Content-Length with a capital, so that the head carries one. The writer's own
// is the field named "content-length" in the list, or the one it adds for the
// body: a response that is not a HEAD's and gets one of those leaves the
// capital ones out. On a HEAD every length is a declared one, chosen as
// stream.OneOfEach chooses: the first, or a later one where the first is "0".
// ok is false where the list stays as it is: the writer adds no length (a
// status without content and no body). Out of line: only such a list comes here.
//
//go:noinline
func (a *h1ResponseAdapter) oneLength(status int, headers [][2]string, bodyLen int) (out [][2]string, ok bool) {
	pick, own := -1, false
	for i, h := range headers {
		if !strings.EqualFold(h[0], "content-length") {
			continue
		}
		own = own || h[0] == "content-length"
		if pick < 0 || headers[pick][1] == "0" {
			pick = i
		}
	}
	if !a.isHEAD && !own && bodyLen == 0 && !mustFrameEmptyBody(status) {
		return nil, false
	}
	out = make([][2]string, 0, len(headers))
	for i, h := range headers {
		switch {
		case !strings.EqualFold(h[0], "content-length"):
			out = append(out, h)
		case a.isHEAD && i == pick:
			out = append(out, [2]string{"content-length", h[1]})
		case !a.isHEAD && h[0] == "content-length":
			out = append(out, h)
		}
	}
	// As in stream.OneOfEach: a list of two that ends in content-length has its
	// first field read as the content-type, so another field goes after it.
	if len(out) == 2 && out[1][0] == "content-length" && !strings.EqualFold(out[0][0], "content-type") {
		out[0], out[1] = out[1], out[0]
	}
	return out, true
}

// dropDateLine removes the date line of the response head in buf. A writer
// calls it before it appends a date field of the handler's, under the name
// "date" whatever the handler wrote, so the line it removes is the writer's own,
// or an earlier one of the handler's: a response has one Date, the handler's,
// the last one if it set several, as it has one Content-Type (celeris#1811).
// Out of line: only such a response comes here.
//
//go:noinline
func dropDateLine(buf []byte) []byte {
	i := bytes.Index(buf, []byte("\r\ndate: "))
	if i < 0 {
		return buf
	}
	i += len(crlf)
	j := i + bytes.IndexByte(buf[i:], '\n') + 1
	return append(buf[:i], buf[j:]...)
}

// appendCachedStatus200Date appends the fused "HTTP/1.1 200 OK\r\ndate: ...\r\n"
// block. Falls back to two separate appends if the cache isn't ready.
func appendCachedStatus200Date(buf []byte) []byte {
	if p := cachedStatus200DatePtr.Load(); p != nil {
		return append(buf, (*p)...)
	}
	buf = appendStatusLine(buf, 200)
	return appendCachedDate(buf)
}

var (
	statusLine200 = []byte("HTTP/1.1 200 OK\r\n")
	statusLine201 = []byte("HTTP/1.1 201 Created\r\n")
	statusLine204 = []byte("HTTP/1.1 204 No Content\r\n")
	statusLine301 = []byte("HTTP/1.1 301 Moved Permanently\r\n")
	statusLine302 = []byte("HTTP/1.1 302 Found\r\n")
	statusLine304 = []byte("HTTP/1.1 304 Not Modified\r\n")
	statusLine400 = []byte("HTTP/1.1 400 Bad Request\r\n")
	statusLine401 = []byte("HTTP/1.1 401 Unauthorized\r\n")
	statusLine403 = []byte("HTTP/1.1 403 Forbidden\r\n")
	statusLine404 = []byte("HTTP/1.1 404 Not Found\r\n")
	statusLine500 = []byte("HTTP/1.1 500 Internal Server Error\r\n")
	statusLine502 = []byte("HTTP/1.1 502 Bad Gateway\r\n")
	statusLine503 = []byte("HTTP/1.1 503 Service Unavailable\r\n")

	crlf = []byte("\r\n")

	// Pre-built content-type header lines for common MIME types.
	// Avoids per-byte append and sanitization on the hot path.
	ctJSON  = []byte("content-type: application/json\r\n")
	ctPlain = []byte("content-type: text/plain\r\n")
	ctHTML  = []byte("content-type: text/html; charset=utf-8\r\n")
	ctXML   = []byte("content-type: application/xml\r\n")
	ctOctet = []byte("content-type: application/octet-stream\r\n")

	// Pre-built header name prefix for content-length.
	clPrefix = []byte("content-length: ")
)

var responseBufferPool = sync.Pool{
	New: func() any {
		b := make([]byte, 0, 32768)
		return &b
	},
}

func getResponseBuffer() *[]byte {
	return responseBufferPool.Get().(*[]byte)
}

func putResponseBuffer(p *[]byte) {
	const maxPoolBufferCap = 128 << 10 // 128 KB
	if cap(*p) > maxPoolBufferCap {
		return // let GC reclaim; pool will allocate fresh 32KB
	}
	*p = (*p)[:0]
	responseBufferPool.Put(p)
}

type h1ResponseAdapter struct {
	write     func([]byte)
	writeBody func([]byte) // optional scatter-gather body writer (zero-copy body)
	// sendFile, when non-nil, drives a zero-copy sendfile(2) response on
	// the owning engine. It receives the pre-built response header block
	// (status line + date + headers + framing, ending in the blank CRLF)
	// and the file slice to transfer. The engine takes responsibility for
	// the file slice from the call onward (it dups the descriptor), so the
	// caller may close its own *os.File once WriteFileResponse returns.
	// Installed by sendfile-capable engines (epoll); nil elsewhere, which
	// makes WriteFileResponse decline (handled=false) so the caller falls
	// back to the buffered path. Only set in non-async mode — the async
	// dispatch goroutine would race the worker on the sendfile state.
	sendFile func(header []byte, file *os.File, offset, length int64) error
	// writeErr, when non-nil, is the engine's write-error query
	// (H1State.SetWriteErrQuery): a streaming Write asks it with the size of
	// the chunk before it stages it, and Write and Close ask it after the
	// write hook, which cannot report an error itself (Flush asks it only
	// after Detach). werr latches what it returned for the rest of the
	// response (the engine closes a connection it reports on, so it never
	// outlives one); WriteHeader starts a response and clears it. Only the
	// streaming methods touch either: WriteResponse and the other
	// whole-response paths are not affected. Like the rest of the
	// adapter they are not safe for concurrent use: calls on one StreamWriter
	// must be serialised.
	writeErr  WriteErrQuery
	werr      error
	keepAlive bool
	isHEAD    bool
	// handlerCloseStays: a handler's Connection: close does not end the
	// connection (H1State.HandlerCloseStays, io_uring's fixed-file mode,
	// celeris#1695/#1699). Read only when the header scan says close. In the
	// padding before shutdown.
	handlerCloseStays bool
	// shutdown is H1State.Shutdown, wired once with the write hook: a final
	// response (status 200 and up) written while it is up says
	// Connection: close and clears keepAlive, which handleH1Request turns into
	// the end of the connection (see closing).
	shutdown *atomic.Bool
	// A streamed response (WriteHeader, Write, Close) keeps its own state, set
	// by WriteHeader and cleared for each request (handleH1Request), so that
	// what a later chunk does depends on the request that began the response
	// and not on whatever request the adapter holds by then (celeris#889).
	// Like the rest of the adapter, not safe for concurrent use; the handler
	// that detached owns it, and handleH1Request reads it only for a response
	// the handler did not detach.
	//
	// streamBegun: WriteHeader has begun a response, and streamNoBody says it has
	// none: a HEAD's, or one with a status that has no content (headers only, no
	// chunk, no last chunk). streamOpen: a chunked
	// response is under way and its last chunk has not been sent (a HEAD's, and
	// one with no content, 1xx, 204 and 304, never is). streamBroken: the
	// handler failed after its headers went out.
	streamBegun  bool
	streamNoBody bool
	streamOpen   bool
	streamBroken bool
	// streamInterim: the last WriteHeader was a 1xx, so no final response has
	// been sent (handleH1Request answers one when the handler returns).
	streamInterim bool
	// streamDeclared is the content-length WriteHeader was given (-1: none,
	// declaredInvalid: one that cannot be held to) and streamWritten the body
	// bytes Write has staged: a response its handler leaves unclosed is ended
	// only if they agree.
	streamDeclared int64
	streamWritten  int64
	// chunkBuf is the scratch a streamed chunk is framed in. Every write hook
	// copies its argument before it returns (the engines append it to their
	// send buffer), so it is reused for the next chunk; it never grows past
	// maxChunkScratch, a larger chunk is framed in a buffer of its own. Once
	// the stream is detached (UpdateWriteFn), a long-lived writer keeps at most
	// chunkScratchKeep (scratchDetached).
	chunkBuf        []byte
	scratchDetached bool
	hijackFn        func() (net.Conn, error)
	hijacked        bool
	gate            atomic.Uint32 // orders a StreamWriter call in flight against Detach (holdStream); in what was padding
	respBuf         []byte        // per-connection reusable response buffer, avoids sync.Pool per request
}

// sendfileThreshold is the minimum body size at which the H1 response
// path prefers sendfile(2) over a buffered write. Below ~16 KiB a
// buffered write coalesces with the header block into a single send and
// avoids the extra sendfile syscall (and the loss of header+body fusion);
// the zero-copy win only materialises for larger bodies. Static-file
// benchmarks and the kernel's own small-send copy threshold both put the
// crossover in this neighbourhood.
const sendfileThreshold = 16 << 10

func (a *h1ResponseAdapter) Hijack(_ *stream.Stream) (net.Conn, error) {
	if a.hijackFn == nil {
		return nil, stream.ErrHijackNotSupported
	}
	conn, err := a.hijackFn()
	if err == nil {
		a.hijacked = true
	}
	return conn, err
}

var _ stream.Hijacker = (*h1ResponseAdapter)(nil)
var _ stream.FileResponder = (*h1ResponseAdapter)(nil)

// mustFrameEmptyBody reports whether an HTTP/1.1 response with no body
// requires explicit framing (Content-Length: 0 or Transfer-Encoding) on
// a keep-alive connection.
//
// RFC 9110 §15 + RFC 9112 §6.2:
//
//   - 1xx (Informational) and 204 (No Content) MUST NOT include
//     Content-Length, and have no body — keep-alive parsers know they
//     finish at the trailing CRLF, no framing required.
//   - 304 (Not Modified) — Content-Length is optional, and parsers
//     never expect a body. We omit it for symmetry with 1xx/204.
//   - Every other status (2xx ≠ 204, 3xx, 4xx, 5xx) with an empty body
//     MUST advertise the absence to the keep-alive client; otherwise
//     the client waits for body bytes forever — exactly the hang
//     observed by the probatorium walker against iouring/epoll when
//     it received a 301 redirect from c.Redirect / c.NoContent.
func mustFrameEmptyBody(status int) bool {
	switch {
	case status >= 100 && status < 200:
		return false
	case status == 204, status == 304:
		return false
	default:
		return true
	}
}

// closing reports whether the response being written with status and headers
// ends the connection: the request said so (keepAlive already false), the
// engine's shutdown has begun (celeris#884, celeris#885: every final response
// written from then on says Connection: close and the connection ends after it,
// as the engines' gate does for a request it meets, H1State.CloseAfter), or the
// handler's own headers say Connection: close (celeris#1695, RFC 9112 section
// 9.6, as net/http does). It is read when the head is built, so a handler that
// was already running when Shutdown began (a sync handler holding its loop, an
// Async-route handler on its goroutine) is covered, not just a request read
// after it. An interim response (1xx, which includes 101 Switching Protocols of
// an upgrade) is not final: it neither says close nor ends the connection.
//
// A response that closes clears keepAlive, which handleH1Request turns into
// the end of the connection once the response has gone out. It does not read
// the adapter of a handler that detached: the engine closes that connection
// once done has been called and the handler has returned (celeris#1768),
// unless it was hijacked, upgraded to a WebSocket or taken for raw writes.
func (a *h1ResponseAdapter) closing(status int, headers [][2]string) bool {
	if !a.keepAlive {
		return true
	}
	// A status below 100 goes out as 500 (wireStatus): it is final too. Nested,
	// so that a final status still costs the one compare.
	if status < 200 {
		if wireStatus(status) == status {
			return false
		}
	}
	if sd := a.shutdown; (sd != nil && sd.Load()) || (len(headers) > 0 && h1HeadersSayClose(headers) && !a.handlerCloseStays) {
		a.keepAlive = false
		return true
	}
	return false
}

// h1HeadersSayClose reports whether "close" is a member of the comma-separated
// value of any Connection field in headers, without regard to case
// (celeris#1695). One length compare per field for the common response, which
// has no Connection field.
func h1HeadersSayClose(headers [][2]string) bool {
	for i := range headers {
		if len(headers[i][0]) == len("connection") && h1FieldSaysClose(headers[i][0], headers[i][1]) {
			return true
		}
	}
	return false
}

// h1FieldSaysClose is h1HeadersSayClose for one field whose name has the length
// of "connection". Out of line, so that the walks keep their registers.
//
//go:noinline
func h1FieldSaysClose(name, value string) bool {
	if !strings.EqualFold(name, "connection") {
		return false
	}
	for member := range strings.SplitSeq(value, ",") {
		if strings.EqualFold(strings.Trim(member, " \t"), "close") {
			return true
		}
	}
	return false
}

// capitalLengthList returns the list WriteResponse writes a head from when
// headers names Content-Length with a capital. The list is rewritten as often as
// the writer would have to start the head over, and in the order the fields ask
// for it: a second length or type in lower case takes stream.OneOfEach
// (celeris#1811), a capital length takes oneLength. Out of line: only such a
// list comes here.
//
//go:noinline
func (a *h1ResponseAdapter) capitalLengthList(status int, headers [][2]string, bodyLen int) [][2]string {
	capital := func(name string) bool {
		return len(name) == len("content-length") && name != "content-length" && strings.EqualFold(name, "content-length")
	}
rewrite:
	for {
		// A list of two that ends in content-length: only its first field's name
		// is looked at.
		if len(headers) == 2 && headers[1][0] == "content-length" {
			if !writerKnowsType(headers[0][1]) && capital(headers[0][0]) {
				if list, ok := a.oneLength(status, headers, bodyLen); ok {
					headers = list
					continue
				}
			}
			return headers
		}
		hasContentLength, hasContentType := false, false
		for _, h := range headers {
			switch {
			case h[0] == "content-length":
				if hasContentLength {
					headers = stream.OneOfEach(headers, a.isHEAD)
					continue rewrite
				}
				hasContentLength = true
			case h[0] == "content-type":
				if hasContentType {
					headers = stream.OneOfEach(headers, a.isHEAD)
					continue rewrite
				}
				hasContentType = true
			case capital(h[0]):
				if list, ok := a.oneLength(status, headers, bodyLen); ok {
					headers = list
					continue rewrite
				}
			}
		}
		return headers
	}
}

// h1HeaderScan is the one walk a head writer that sends a Content-Length of its
// own makes over the handler's fields before it writes: scanClose, a Connection
// field says close (h1HeadersSayClose); scanCapital, a Content-Length is spelt
// with a capital (celeris#1695 and the writer's one length); scanCoding, there
// is a Transfer-Encoding, which such a head does not send.
//
// scanned has a bit for each length of those three names, so one test looks a
// field of another length past (a length of 32 or more that shares a bit is
// told apart by h1ScanField), and no field is copied. The writer's own
// "content-length" is looked past here too, and so is a name of 17 bytes that
// does not begin with a t (x-ratelimit-limit), without a call.
func h1HeaderScan(headers [][2]string) (found uint8) {
	for i := range headers {
		if scanned>>(uint(len(headers[i][0]))&31)&1 == 0 || headers[i][0] == "content-length" ||
			len(headers[i][0]) == len("transfer-encoding") && headers[i][0][0]|0x20 != 't' {
			continue
		}
		found |= h1ScanField(headers[i][0], headers[i][1])
	}
	return found
}

const scanned uint32 = 1<<len("connection") | 1<<len("content-length") | 1<<len("transfer-encoding")

const (
	scanClose uint8 = 1 << iota
	scanCapital
	scanCoding
)

// h1ScanField is h1HeaderScan for a field it has to look at.
//
//go:noinline
func h1ScanField(name, value string) uint8 {
	switch {
	case len(name) == len("connection"):
		if h1FieldSaysClose(name, value) {
			return scanClose
		}
	case strings.EqualFold(name, "content-length"):
		return scanCapital
	case strings.EqualFold(name, "transfer-encoding"):
		return scanCoding
	}
	return 0
}

// withoutTransferEncoding returns headers without the Transfer-Encoding fields,
// in any spelling: a response written whole, or a file, goes out with the
// writer's Content-Length, and a client cannot read it under a coding the body
// does not have. Out of line: only such a list comes here.
//
//go:noinline
func withoutTransferEncoding(headers [][2]string) [][2]string {
	out := make([][2]string, 0, len(headers))
	for _, h := range headers {
		if !strings.EqualFold(h[0], "transfer-encoding") {
			out = append(out, h)
		}
	}
	// As in stream.OneOfEach: a list of two that ends in content-length has its
	// first field read as the content-type, so another field goes after it.
	if len(out) == 2 && out[1][0] == "content-length" && !strings.EqualFold(out[0][0], "content-type") {
		out[0], out[1] = out[1], out[0]
	}
	return out
}

// writerKnowsType reports whether WriteResponse has a whole content-type line
// for v, the value it reads a list of two's first field by.
func writerKnowsType(v string) bool {
	switch v {
	case "application/json", "text/plain", "text/html; charset=utf-8", "application/xml", "application/octet-stream":
		return true
	}
	return false
}

// withoutCapitalLengths returns headers without the Content-Length fields spelt
// with a capital, for a head whose length is the writer's (a file's). Out of
// line: only such a list comes here.
//
//go:noinline
func withoutCapitalLengths(headers [][2]string) [][2]string {
	out := make([][2]string, 0, len(headers))
	for _, h := range headers {
		if h[0] == "content-length" || !strings.EqualFold(h[0], "content-length") {
			out = append(out, h)
		}
	}
	return out
}

// withoutConnectionHeaders returns headers with every Connection entry removed,
// for a response that ends the connection: it carries the one
// "connection: close" the head builders append, as net/http's response written
// after Shutdown began carries one (a handler's "Connection: keep-alive" is
// replaced, its "Connection: close" is not repeated). The common case, no such
// header, returns headers itself and allocates nothing. Cold: only a closing
// response asks.
func withoutConnectionHeaders(headers [][2]string) [][2]string {
	n := 0
	for _, h := range headers {
		if len(h[0]) == len("connection") && strings.EqualFold(h[0], "connection") {
			n++
		}
	}
	if n == 0 {
		return headers
	}
	out := make([][2]string, 0, len(headers)-n)
	for _, h := range headers {
		if len(h[0]) == len("connection") && strings.EqualFold(h[0], "connection") {
			continue
		}
		out = append(out, h)
	}
	return out
}

func (a *h1ResponseAdapter) WriteResponse(_ *stream.Stream, status int, headers [][2]string, body []byte) error {
	// Reuse per-connection buffer. This eliminates sync.Pool Get/Put
	// per response (~40ns). The buffer grows as needed and persists
	// across requests on the same keep-alive connection.
	buf := a.respBuf[:0]
	// The headers are walked once; closing reads them again only where one of
	// them says close. Of the writer's own two, as Blob gives them, only the
	// first is to be looked at: the second is "content-length".
	var found uint8
	if len(headers) == 2 && headers[1][0] == "content-length" {
		if name := headers[0][0]; scanned&(1<<(uint(len(name))&31)) != 0 && name != "content-length" {
			found = h1ScanField(name, headers[0][1])
		}
	} else {
		found = h1HeaderScan(headers)
	}
	var saying [][2]string
	if found&scanClose != 0 {
		saying = headers
	}
	closing := a.closing(status, saying)
	if closing && (status >= 200 || status < 100) { // an interim head's Connection (101: Upgrade) is the handler's
		headers = withoutConnectionHeaders(headers)
	}
	if found&scanCoding != 0 {
		headers = withoutTransferEncoding(headers)
	}
	// A Content-Length spelt with a capital: the list the head is written from
	// carries one length (oneLength). Not the list of two whose first field is
	// read as a content type by its value alone.
	if found&scanCapital != 0 && (len(headers) != 2 || headers[1][0] != "content-length" || !writerKnowsType(headers[0][1])) {
		headers = a.capitalLengthList(status, headers, len(body))
	}

	// Ultra-fast path: 200 + 2 standard headers (content-type, content-length)
	// where the content-type is one of the cached common types — collapse
	// status line + date + content-type into a single fused append. Falls
	// through to the per-step path on cache miss or non-200 / unusual
	// shapes.
	if status == 200 && len(headers) == 2 && headers[1][0] == "content-length" {
		var fused *[]byte
		switch headers[0][1] {
		case "application/json":
			fused = cachedStatus200DateCTJSONPtr.Load()
		case "text/plain":
			fused = cachedStatus200DateCTPlainPtr.Load()
		case "text/html; charset=utf-8":
			fused = cachedStatus200DateCTHTMLPtr.Load()
		case "application/xml":
			fused = cachedStatus200DateCTXMLPtr.Load()
		case "application/octet-stream":
			fused = cachedStatus200DateCTOctetPtr.Load()
		}
		if fused != nil {
			buf = append(buf, (*fused)...)
			buf = append(buf, clPrefix...)
			buf = append(buf, headers[1][1]...)
			buf = append(buf, crlf...)
			if closing {
				buf = append(buf, "connection: close\r\n"...)
			}
			buf = append(buf, crlf...)
			if len(body) > 0 && !a.isHEAD {
				if len(body) >= 8192 && a.writeBody != nil {
					a.write(buf)
					a.respBuf = buf
					a.writeBody(body)
					return nil
				}
				a.write(buf)
				a.respBuf = buf
				a.write(body)
				return nil
			}
			a.write(buf)
			a.respBuf = buf
			return nil
		}
	}

	// Fast path: status 200 uses fused status+date block (one append).
	if status == 200 {
		buf = appendCachedStatus200Date(buf)
	} else {
		buf = appendStatusLine(buf, status)
		buf = appendCachedDate(buf)
	}

	// Fast path: exactly 2 headers from Blob() (content-type, content-length).
	// This is the dominant case for API responses. Skip per-header string
	// comparisons and the hasContentLength flag entirely.
	// Guard: verify the second header is actually content-length to avoid
	// misframing responses from callers that pass non-CL 2-header slices.
	if len(headers) == 2 && headers[1][0] == "content-length" {
		// First header: content-type (from Blob).
		switch headers[0][1] {
		case "application/json":
			buf = append(buf, ctJSON...)
		case "text/plain":
			buf = append(buf, ctPlain...)
		case "text/html; charset=utf-8":
			buf = append(buf, ctHTML...)
		case "application/xml":
			buf = append(buf, ctXML...)
		case "application/octet-stream":
			buf = append(buf, ctOctet...)
		default:
			// A list of two that the handler built may lead with its date.
			name := headers[0][0]
			if isDateName(name) {
				buf, name = dropDateLine(buf), "date"
			}
			buf = append(buf, name...)
			buf = append(buf, ": "...)
			buf = append(buf, headers[0][1]...)
			buf = append(buf, crlf...)
		}
		// Second header: content-length (from Blob).
		buf = append(buf, clPrefix...)
		buf = append(buf, headers[1][1]...)
		buf = append(buf, crlf...)
	} else {
		// General path: merged loop checks for content-length while appending.
		// At a second content-length or content-type (the handler set one next
		// to the writer's) the response is written over from a list with one of
		// each (celeris#1811). Nothing of it has left buf by then.
		hasContentLength, hasContentType := false, false
		for _, h := range headers {
			if h[0] == "content-length" {
				if hasContentLength {
					return a.WriteResponse(nil, status, stream.OneOfEach(headers, a.isHEAD), body)
				}
				hasContentLength = true
			}
			if h[0] == "content-type" {
				if hasContentType {
					return a.WriteResponse(nil, status, stream.OneOfEach(headers, a.isHEAD), body)
				}
				hasContentType = true
				switch h[1] {
				case "application/json":
					buf = append(buf, ctJSON...)
					continue
				case "text/plain":
					buf = append(buf, ctPlain...)
					continue
				case "text/html; charset=utf-8":
					buf = append(buf, ctHTML...)
					continue
				case "application/xml":
					buf = append(buf, ctXML...)
					continue
				case "application/octet-stream":
					buf = append(buf, ctOctet...)
					continue
				}
			}
			if isDateName(h[0]) {
				buf, h[0] = dropDateLine(buf), "date"
			}
			// Headers here are pre-validated CRLF-free: SetHeader/AddHeader
			// sanitize at set time; SetHeaderTrust/AppendRespHeader push
			// that invariant onto the caller. Skipping the per-header
			// scan is worth ~2.24% CPU on the realistic-API hot path.
			buf = append(buf, h[0]...)
			buf = append(buf, ": "...)
			buf = append(buf, h[1]...)
			buf = append(buf, crlf...)
		}
		if !hasContentLength && (len(body) > 0 || mustFrameEmptyBody(status)) {
			buf = append(buf, clPrefix...)
			buf = strconv.AppendInt(buf, int64(len(body)), 10)
			buf = append(buf, crlf...)
		}
	}

	if closing {
		buf = append(buf, "connection: close\r\n"...)
	}

	buf = append(buf, crlf...)

	// RFC 9110 §9.3.2: HEAD responses MUST NOT contain a message body.
	// Content-Length is still included above to indicate the size that
	// would be returned for a GET, but no bytes are sent.
	if len(body) > 0 && !a.isHEAD {
		// Scatter-gather for large bodies (epoll's writev(2)): ships headers +
		// body in one syscall without copying body bytes.
		if len(body) >= 8192 && a.writeBody != nil {
			a.write(buf)
			a.respBuf = buf
			a.writeBody(body)
			return nil
		}
		// Two-write path for small bodies: writeFn just appends to
		// cs.writeBuf, so two calls land headers and body back-to-back
		// without the second body memcpy a single-write would force.
		a.write(buf)
		a.respBuf = buf
		a.write(body)
		return nil
	}

	a.write(buf)
	a.respBuf = buf
	return nil
}

// appendFileResponseHead builds the H1 response header block for a
// sendfile body: status line + date, the caller's headers (with cached
// content-type lines reused), a content-length of bodyLen (one among the
// caller's headers is not sent), the connection-close line when
// not keep-alive, and the terminating blank CRLF. It mirrors the general
// (non-fast) path of WriteResponse so a sendfile response is byte-for-byte
// equivalent to the buffered response that would otherwise be emitted.
func (a *h1ResponseAdapter) appendFileResponseHead(buf []byte, status int, headers [][2]string, bodyLen int64) []byte {
	found := h1HeaderScan(headers) // one walk, as in WriteResponse
	var saying [][2]string
	if found&scanClose != 0 {
		saying = headers
	}
	closing := a.closing(status, saying)
	if closing && (status >= 200 || status < 100) { // an interim head's Connection (101: Upgrade) is the handler's
		headers = withoutConnectionHeaders(headers)
	}
	if found&scanCapital != 0 {
		headers = withoutCapitalLengths(headers)
	}
	if found&scanCoding != 0 {
		headers = withoutTransferEncoding(headers)
	}
	if status == 200 {
		buf = appendCachedStatus200Date(buf)
	} else {
		buf = appendStatusLine(buf, status)
		buf = appendCachedDate(buf)
	}
	// The body's length is known here, so a content-length among the headers
	// is not sent. A second content-type starts the header lines again, once,
	// from a list with one (celeris#1811), as in WriteResponse.
	start, dated := len(buf), false
	for {
		hasContentType, twice := false, false
		for _, h := range headers {
			if h[0] == "content-length" {
				continue
			}
			if h[0] == "content-type" {
				if hasContentType {
					twice = true
					break
				}
				hasContentType = true
				switch h[1] {
				case "application/json":
					buf = append(buf, ctJSON...)
					continue
				case "text/plain":
					buf = append(buf, ctPlain...)
					continue
				case "text/html; charset=utf-8":
					buf = append(buf, ctHTML...)
					continue
				case "application/xml":
					buf = append(buf, ctXML...)
					continue
				case "application/octet-stream":
					buf = append(buf, ctOctet...)
					continue
				}
			}
			if isDateName(h[0]) {
				n := len(buf)
				buf, h[0] = dropDateLine(buf), "date"
				if !dated { // the line that went was the writer's, before start
					start, dated = start-(n-len(buf)), true
				}
			}
			// Headers reach this path pre-validated CRLF-free (same invariant
			// as WriteResponse — Context.Set* sanitize at set time).
			buf = append(buf, h[0]...)
			buf = append(buf, ": "...)
			buf = append(buf, h[1]...)
			buf = append(buf, crlf...)
		}
		if !twice {
			break
		}
		buf, headers = buf[:start], stream.OneOfEach(headers, a.isHEAD)
	}
	buf = append(buf, clPrefix...)
	buf = strconv.AppendInt(buf, bodyLen, 10)
	buf = append(buf, crlf...)
	if closing {
		buf = append(buf, "connection: close\r\n"...)
	}
	return append(buf, crlf...)
}

// WriteFileResponse implements stream.FileResponder. It serves [offset,
// offset+length) of file as the response body via the engine's zero-copy
// sendfile(2) path. Returns handled=false (emitting nothing) when the
// zero-copy path is unavailable or unwanted — no sendfile hook installed
// (engine not sendfile-capable, or async mode), or the body is below
// sendfileThreshold — so the caller falls back to the buffered path.
//
// The HEAD-request invariant is enforced here: for HEAD we emit the
// header block (with the correct content-length) and NO body bytes, and
// we never invoke the sendfile hook.
func (a *h1ResponseAdapter) WriteFileResponse(_ *stream.Stream, status int, headers [][2]string, file *os.File, offset, length int64) (bool, error) {
	if a.sendFile == nil {
		return false, nil
	}
	// HEAD: headers only, no body, no sendfile. Build + write the header
	// block (content-length reflects the would-be GET body size) and return
	// handled — the caller must not also write a body.
	if a.isHEAD {
		buf := a.respBuf[:0]
		buf = a.appendFileResponseHead(buf, status, headers, length)
		a.write(buf)
		a.respBuf = buf
		return true, nil
	}
	if length < sendfileThreshold {
		// Small body: a buffered write coalesces header+body better than a
		// separate sendfile syscall. Decline so the caller uses read+write.
		return false, nil
	}
	// Build the header block into a fresh buffer (NOT a.respBuf — the
	// engine keeps the header slice referenced until the sendfile drains,
	// and a.respBuf is reused by the next response on this conn).
	header := a.appendFileResponseHead(nil, status, headers, length)
	if err := a.sendFile(header, file, offset, length); err != nil {
		return true, err
	}
	return true, nil
}

// h2ReserveSend atomically reserves AND debits up to n bytes of send credit for
// stream s across BOTH the per-stream and the connection-level send windows
// (RFC 7540 §6.9), returning how many bytes may be sent now (the caller MUST
// send exactly that many and buffer the rest). A return ≤ 0 means the stream
// must stall because at least one window is exhausted. Reserving+debiting in
// one atomic step (vs clamp-then-debit against a stale window) is what prevents
// the event loop and a worker goroutine from over-subscribing a shared window.
// When mgr is nil (unit-test adapters constructed without a manager) only the
// per-stream window applies, preserving the single-window behaviour.
func h2ReserveSend(mgr *stream.Manager, s *stream.Stream, n int) int {
	if n <= 0 {
		return 0
	}
	// A request over MaxInt32 is asked for as MaxInt32: int32(n) wraps to
	// zero or a negative number, which the windows refuse, and a loop that
	// waits for them to open would spin on a Write of 2 GiB or more.
	n = min(n, math.MaxInt32)
	if mgr != nil {
		return int(mgr.ReserveSendWindow(s, int32(n)))
	}
	win := s.GetWindowSize()
	if win <= 0 {
		return 0
	}
	if int32(n) > win {
		n = int(win)
	}
	s.DeductWindow(int32(n))
	return n
}

// h2InlineResponseAdapter writes H2 response frames directly to outBuf.
// Used by inline handlers that execute on the event loop thread. Bypasses
// the sharded write queue entirely (no mutex, no eventfd, no goroutine).
// Safe only when called from the event loop under H2State.mu.
type h2InlineResponseAdapter struct {
	outBuf       *bytes.Buffer
	maxFrameSize uint32          // peer's advertised MAX_FRAME_SIZE (updated via Refresh)
	manager      *stream.Manager // peer-SETTINGS-aware source of max frame size
	enc          h2StreamEncoder // per-connection encoder (no sync.Pool needed for inline path)
	// queue is this connection's sharded-queue adapter. Incremental streaming
	// (the Streamer methods: WriteHeader/Write/Flush/Close) MUST delegate to it
	// — a streaming response (SSE, chunked) may be produced by a detached/async
	// goroutine that cannot write outBuf directly (outBuf is event-loop-thread +
	// H2State.mu only). Only WriteResponse — the buffered inline GET/HEAD fast
	// path, always on the event loop — writes straight to outBuf. See celeris#408.
	queue *h2ResponseAdapter
}

// EventLoopLogger implements stream.EventLoopRun: this writer is given only to
// a handler that the processor runs inline, on the thread that fed it the
// connection's bytes (an event loop). It is the server's logger, nil when none
// is set (or in a unit test that built no connection layer).
func (a *h2InlineResponseAdapter) EventLoopLogger() *slog.Logger {
	if a.queue == nil {
		return nil
	}
	return a.queue.log
}

// peerMaxFrame returns the peer's currently-advertised SETTINGS_MAX_FRAME_SIZE.
// Falls back to the adapter's default (cfg.MaxFrameSize, capped to 16 KiB when
// the manager is nil, e.g. in unit tests).
func (a *h2InlineResponseAdapter) peerMaxFrame() uint32 {
	if a.manager != nil {
		return a.manager.GetMaxFrameSize()
	}
	if a.maxFrameSize == 0 {
		return 16384
	}
	return a.maxFrameSize
}

// oneFraming returns headers with one content-type and one content-length
// (celeris#1811), for a list of more than two fields. Context.Blob's list
// begins with its own two, lower case: only the fields after them can name
// either again. Any other list is looked at whole. Not inlined: a response
// without a handler header does not reach it.
//
//go:noinline
func oneFraming(headers [][2]string, head bool) [][2]string {
	if headers[0][0] == "content-type" && headers[1][0] == "content-length" {
		for _, h := range headers[2:] {
			if framingName(h[0]) {
				return stream.OneOfEach(headers, head)
			}
		}
		return headers
	}
	if stream.NamesTwice(headers) {
		return stream.OneOfEach(headers, head)
	}
	return headers
}

// framingName reports whether name is content-type or content-length in any
// case. The first letter is looked at before EqualFold, which x-request-id,
// as long as content-type, would otherwise pay for.
func framingName(name string) bool {
	switch len(name) {
	case len("content-type"):
		return name == "content-type" || name[0]|0x20 == 'c' && strings.EqualFold(name, "content-type")
	case len("content-length"):
		return name == "content-length" || name[0]|0x20 == 'c' && strings.EqualFold(name, "content-length")
	}
	return false
}

func (a *h2InlineResponseAdapter) WriteResponse(s *stream.Stream, status int, headers [][2]string, body []byte) error {
	if len(body) > 0 && s.IsHEAD {
		body = nil
	}

	enc := &a.enc

	// Fast path for common responses: status 200 + known content-type +
	// content-length. Uses pre-encoded HPACK bytes for status and
	// content-type, and manual HPACK encoding for content-length (avoids
	// the full encoder's static table lookup + Huffman decision overhead).
	// Skips the responseHeaders construction below entirely — the fast
	// path never feeds the standard encoder.
	var headerBlock []byte
	if status == 200 && len(headers) == 2 && headers[0][0] == "content-type" && headers[1][0] == "content-length" {
		var ctBlock []byte
		switch headers[0][1] {
		case "text/plain":
			ctBlock = hpackCTTextPlain
		case "application/json":
			ctBlock = hpackCTAppJSON
		}
		if ctBlock != nil {
			enc.hpackBuf.Reset()
			enc.hpackBuf.Write(hpackStatus200)
			enc.hpackBuf.Write(ctBlock)
			appendHPACKContentLength(&enc.hpackBuf, headers[1][1])
			appendCachedH2Date(&enc.hpackBuf)
			headerBlock = enc.hpackBuf.Bytes()
		}
	}
	if headerBlock == nil {
		// Slow path: construct the response-header slice (status pseudo-
		// header prepended) only when the standard encoder is actually
		// needed.
		// A framing field of the handler's beside the writer's goes out once
		// (celeris#1811). A response without one has two fields here at most.
		if len(headers) > 2 {
			headers = oneFraming(headers, s.IsHEAD)
		}
		var hdrBuf [16][2]string
		responseHeaders := hdrBuf[:0:16]
		if len(headers)+1 > 16 {
			responseHeaders = make([][2]string, 0, len(headers)+1)
		}
		responseHeaders = append(responseHeaders, [2]string{":status", statusCodeString(status)})
		responseHeaders = append(responseHeaders, headers...)
		var err error
		headerBlock, err = enc.encodeHeaders(responseHeaders)
		if err != nil {
			return fmt.Errorf("HPACK encode error: %w", err)
		}
		if status >= 200 || status < 100 { // no date on a 1xx
			headerBlock = enc.withDate()
		}
	}

	endStream := len(body) == 0
	maxFrame := a.peerMaxFrame()

	// Write frames directly to outBuf — no intermediate allocation.
	// Fast path: single HEADERS frame (fits in one frame, the common case).
	if uint32(len(headerBlock)) <= maxFrame {
		writeH2FrameHeader(a.outBuf, h2FrameHeaders, endStream, s.ID, len(headerBlock))
		a.outBuf.Write(headerBlock)
	} else {
		a.outBuf.Write(appendH2Headers(nil, s.ID, endStream, headerBlock, maxFrame))
	}

	// Flow control: respect BOTH the per-stream and the connection-level
	// send windows for DATA frames (RFC 7540 §6.9). HEADERS don't consume
	// either window, so they are always sent inline above.
	if len(body) > 0 {
		// Reserve+debit both windows atomically for exactly what we send.
		sendLen := h2ReserveSend(a.manager, s, len(body))
		if sendLen <= 0 {
			s.BufferOutbound(body, true)
		} else {
			isEnd := sendLen == len(body)
			// RFC 7540 §4.2: fragment by peer's MAX_FRAME_SIZE (not our own).
			writeH2DataFragmented(a.outBuf, s.ID, isEnd, body[:sendLen], maxFrame)
			if !isEnd {
				s.BufferOutbound(body[sendLen:], true)
			}
		}
	}

	s.SetHeadersSent()
	return nil
}

func (a *h2InlineResponseAdapter) SendGoAway(_ uint32, _ http2.ErrCode, _ []byte) error {
	return nil // handled by connWriter
}

func (a *h2InlineResponseAdapter) MarkStreamClosed(_ uint32) {}

func (a *h2InlineResponseAdapter) IsStreamClosed(_ uint32) bool { return false }

func (a *h2InlineResponseAdapter) WriteRSTStreamPriority(_ uint32, _ http2.ErrCode) error {
	return nil
}

func (a *h2InlineResponseAdapter) CloseConn() error { return nil }

// h2InlineResponseAdapter implements stream.Streamer by delegating incremental
// streaming to the sharded write queue (a.queue). This is what keeps
// StreamWriter()-based responses (SSE, chunked) working when an inline-eligible
// route streams: Context.StreamWriter() type-asserts ResponseWriter.(Streamer),
// so the inline writer MUST be a Streamer or streaming 500s. The queue path is
// safe from a detached/async streaming goroutine; direct-outBuf (WriteResponse)
// is not. See celeris#408.
func (a *h2InlineResponseAdapter) WriteHeader(s *stream.Stream, status int, headers [][2]string) error {
	return a.queue.WriteHeader(s, status, headers)
}

func (a *h2InlineResponseAdapter) Write(s *stream.Stream, data []byte) error {
	return a.queue.Write(s, data)
}

func (a *h2InlineResponseAdapter) Flush(s *stream.Stream) error {
	return a.queue.Flush(s)
}

func (a *h2InlineResponseAdapter) Close(s *stream.Stream) error {
	return a.queue.Close(s)
}

func (a *h2InlineResponseAdapter) WriteHeaderUse(s *stream.Stream, gen uint64, status int, headers [][2]string) error {
	status = wireStatus(status)
	return a.queue.WriteHeaderUse(s, gen, status, headers)
}

func (a *h2InlineResponseAdapter) WriteUse(s *stream.Stream, gen uint64, data []byte) error {
	return a.queue.WriteUse(s, gen, data)
}

func (a *h2InlineResponseAdapter) CloseUse(s *stream.Stream, gen uint64) error {
	return a.queue.CloseUse(s, gen)
}

func (a *h2InlineResponseAdapter) UnsentUse(s *stream.Stream, gen uint64) int {
	return a.queue.UnsentUse(s, gen)
}

func (a *h2InlineResponseAdapter) WaitDrainUse(ctx context.Context, s *stream.Stream, gen uint64, maxUnsent int) error {
	return a.queue.WaitDrainUse(ctx, s, gen, maxUnsent)
}

// AbortWrite implements stream.WriteAborter: the queue adapter's reset.
func (a *h2InlineResponseAdapter) AbortWrite(s *stream.Stream, gen uint64) {
	a.queue.AbortWrite(s, gen)
}

// AbortReset implements stream.AbortResetReporter, as the queue adapter.
func (a *h2InlineResponseAdapter) AbortReset(s *stream.Stream, gen uint64) bool {
	return a.queue.AbortReset(s, gen)
}

// ResetStream queues the RST_STREAM behind the stream's own frames, which an
// inline handler's streamed response sends through the queue (stream.Resetter).
func (a *h2InlineResponseAdapter) ResetStream(s *stream.Stream, code http2.ErrCode) {
	a.queue.ResetStream(s, code)
}

// AnswerFailureAtReturn implements stream.ReturnAnswerer. A stream with only
// interim heads is left to be reset (FailResponse).
func (a *h2InlineResponseAdapter) AnswerFailureAtReturn(s *stream.Stream, status int, headers [][2]string, body []byte) (int, bool) {
	s.EndUseAndWait()
	switch {
	case s.GetHeadersSent():
		return 0, false
	case s.ClosedUnsent():
		return 0, true
	}
	_ = a.WriteResponse(s, status, headers, body)
	return status, false
}

// AnswerEmptyAtReturn implements stream.ReturnAnswerer (celeris#1788).
func (a *h2InlineResponseAdapter) AnswerEmptyAtReturn(s *stream.Stream, headers [][2]string) {
	s.EndUseAndWait()
	if !s.GetHeadersSent() {
		_ = a.WriteResponse(s, 200, headers, nil)
		return
	}
	a.queue.answerAfterInterim(s, headers)
}

// AnswerFailureAtReturn implements stream.ReturnAnswerer. A stream with only
// interim heads is left to be reset (FailResponse).
func (a *h2ResponseAdapter) AnswerFailureAtReturn(s *stream.Stream, status int, headers [][2]string, body []byte) (int, bool) {
	s.EndUseAndWait()
	switch {
	case s.GetHeadersSent():
		return 0, false
	case s.ClosedUnsent():
		return 0, true
	}
	_ = a.WriteResponse(s, status, headers, body)
	return status, false
}

// AnswerEmptyAtReturn implements stream.ReturnAnswerer (celeris#1788).
func (a *h2ResponseAdapter) AnswerEmptyAtReturn(s *stream.Stream, headers [][2]string) {
	s.EndUseAndWait()
	if !s.GetHeadersSent() {
		_ = a.WriteResponse(s, 200, headers, nil)
		return
	}
	a.answerAfterInterim(s, headers)
}

// answerAfterInterim gives a stream that sent only interim heads its final 200,
// queued behind them, as the processor's queueOwedFinalHead does, with the
// handler's headers (celeris#1788). A failed handler's stream is left to be
// reset.
//
//go:noinline
func (a *h2ResponseAdapter) answerAfterInterim(s *stream.Stream, headers [][2]string) {
	if s.Streamed() && !s.FinalHeadSent() && !s.ResponseFailed() && a.WriteHeader(s, 200, headers) == nil {
		_ = a.Close(s)
	}
}

var _ stream.ReturnAnswerer = (*h2InlineResponseAdapter)(nil)
var _ stream.ReturnAnswerer = (*h2ResponseAdapter)(nil)
var _ stream.Streamer = (*h2InlineResponseAdapter)(nil)
var _ stream.UseStreamer = (*h2InlineResponseAdapter)(nil)
var _ stream.WriteAborter = (*h2InlineResponseAdapter)(nil)
var _ stream.WriteAborter = (*h2ResponseAdapter)(nil)
var _ stream.AbortResetReporter = (*h2InlineResponseAdapter)(nil)
var _ stream.AbortResetReporter = (*h2ResponseAdapter)(nil)
var _ stream.Resetter = (*h2InlineResponseAdapter)(nil)
var _ stream.Resetter = (*h2ResponseAdapter)(nil)

type h2ResponseAdapter struct {
	write        func([]byte)
	outBuf       *bytes.Buffer
	writer       *frame.Writer
	writeQueue   *h2ShardedQueue // async response queue (sharded)
	maxFrameSize uint32          // our own advertised MAX_FRAME_SIZE (fallback)
	manager      *stream.Manager // peer-SETTINGS-aware source of max frame size
	// writeTimeout bounds how long sendRest waits for the peer's window
	// (H2Config.WriteTimeout; 0 = no bound).
	writeTimeout time.Duration
	// loops is the engine's watch on its event loops (H2Config.LoopWatch): a pool
	// handler's wait is bounded by WriteTimeout in all while one is stuck.
	loops *stream.LoopWatch
	// log is the server's logger (H2Config.Logger): the reason of each reset of a
	// pool handler's wait is told at Debug level (rate, or an event loop stuck), so
	// that a stream cut by it can be told from one cut by anything else.
	log *slog.Logger
}

// peerMaxFrame returns the peer's currently-advertised SETTINGS_MAX_FRAME_SIZE,
// falling back to the adapter's default when the manager hasn't been wired yet.
func (a *h2ResponseAdapter) peerMaxFrame() uint32 {
	if a.manager != nil {
		return a.manager.GetMaxFrameSize()
	}
	if a.maxFrameSize == 0 {
		return 16384
	}
	return a.maxFrameSize
}

// h2BeforeEnqueueHook is a test seam: WriteResponse calls it, when it is set,
// after it has reserved the windows and built its frames and just before it
// queues them, so a test can put a WINDOW_UPDATE at the one point where a pool
// handler is exposed to one (celeris#903). Production code never sets it.
var h2BeforeEnqueueHook func(a *h2ResponseAdapter, s *stream.Stream)

// WriteResponse builds complete response frame bytes using a goroutine-local
// HPACK encoder (dynamic table = 0) and enqueues them to the write queue.
// No shared locks are held during encoding — concurrent streams encode independently.
func (a *h2ResponseAdapter) WriteResponse(s *stream.Stream, status int, headers [][2]string, body []byte) error {
	// RFC 9110 §9.3.2: HEAD responses MUST NOT contain a message body.
	if len(body) > 0 && s.IsHEAD {
		body = nil
	}

	// Fast path: status 200 + common content-type + content-length.
	// Uses pre-encoded HPACK bytes (dynamic table = 0, deterministic).
	if status == 200 && len(headers) == 2 && headers[0][0] == "content-type" && headers[1][0] == "content-length" {
		var ctBlock []byte
		switch headers[0][1] {
		case "text/plain":
			ctBlock = hpackCTTextPlain
		case "application/json":
			ctBlock = hpackCTAppJSON
		}
		if ctBlock != nil {
			enc := getH2StreamEncoder()
			enc.hpackBuf.Reset()
			enc.hpackBuf.Write(hpackStatus200)
			enc.hpackBuf.Write(ctBlock)
			appendHPACKContentLength(&enc.hpackBuf, headers[1][1])
			appendCachedH2Date(&enc.hpackBuf)
			headerBlock := enc.hpackBuf.Bytes()

			endStream := len(body) == 0 || s.IsHEAD
			if s.IsHEAD {
				body = nil
			}
			maxFrame := a.peerMaxFrame()
			// Reserve+debit both windows atomically for exactly what we send.
			sendLen := h2ReserveSend(a.manager, s, len(body))

			pooled := getH2FrameBuf()
			frameBuf := (*pooled)[:0]
			// Room for what goes out now, the HEADERS and the DATA the
			// windows took; not for the whole body (celeris#893).
			estimatedSize := h2FrameBufSize(len(headerBlock), sendLen, maxFrame)
			if cap(frameBuf) < estimatedSize {
				frameBuf = make([]byte, 0, estimatedSize)
			}
			frameBuf = appendH2Headers(frameBuf, s.ID, endStream, headerBlock, maxFrame)
			var rest []byte
			if len(body) > 0 {
				frameBuf, rest = a.stageBody(s, frameBuf, body, sendLen, maxFrame)
			}
			putH2StreamEncoder(enc)
			*pooled = frameBuf
			if h := h2BeforeEnqueueHook; h != nil {
				h(a, s)
			}
			a.writeQueue.Enqueue(s.ID, pooled)
			s.SetHeadersSent()
			if len(rest) > 0 {
				return a.finishBody(s, rest, maxFrame)
			}
			return nil
		}
	}

	enc := getH2StreamEncoder()

	// Stack-allocated header buffer for common case (≤7 response headers).
	// A framing field of the handler's beside the writer's goes out once
	// (celeris#1811). A response without one has two fields here at most.
	if len(headers) > 2 {
		headers = oneFraming(headers, s.IsHEAD)
	}
	var hdrBuf [16][2]string
	responseHeaders := hdrBuf[:0:16]
	if len(headers)+1 > 16 {
		responseHeaders = make([][2]string, 0, len(headers)+1)
	}
	responseHeaders = append(responseHeaders, [2]string{":status", statusCodeString(status)})
	responseHeaders = append(responseHeaders, headers...)

	headerBlock, err := enc.encodeHeaders(responseHeaders)
	if err != nil {
		putH2StreamEncoder(enc)
		return fmt.Errorf("HPACK encode error: %w", err)
	}
	if status >= 200 || status < 100 { // no date on a 1xx
		headerBlock = enc.withDate()
	}

	endStream := len(body) == 0
	maxFrame := a.peerMaxFrame()
	// Reserve+debit both windows atomically for exactly what we send.
	sendLen := h2ReserveSend(a.manager, s, len(body))

	// Use pooled frame buffer to eliminate per-response allocation.
	pooled := getH2FrameBuf()
	frameBuf := (*pooled)[:0]

	// Ensure capacity for what goes out now: the HEADERS and the DATA the
	// windows took, not the whole body (celeris#893).
	estimatedSize := h2FrameBufSize(len(headerBlock), sendLen, maxFrame)
	if cap(frameBuf) < estimatedSize {
		frameBuf = make([]byte, 0, estimatedSize)
	}

	frameBuf = appendH2Headers(frameBuf, s.ID, endStream, headerBlock, maxFrame)

	var rest []byte
	if len(body) > 0 {
		frameBuf, rest = a.stageBody(s, frameBuf, body, sendLen, maxFrame)
	}

	putH2StreamEncoder(enc)

	*pooled = frameBuf
	if h := h2BeforeEnqueueHook; h != nil {
		h(a, s)
	}
	a.writeQueue.Enqueue(s.ID, pooled)

	s.SetHeadersSent()
	if len(rest) > 0 {
		return a.finishBody(s, rest, maxFrame)
	}
	return nil
}

// maxH2FrameBufHint bounds the frame-buffer sizes computed up front: a
// buffer past it is left to grow by append, so a size computation cannot
// overflow whatever lengths it is given.
const maxH2FrameBufHint = 1 << 30

// h2DataFramesLen is the size of n bytes of DATA framed by maxFrame, or 0
// (no up-front size) when n or maxFrame is out of range.
func h2DataFramesLen(n int, maxFrame uint32) int {
	if n <= 0 || n > maxH2FrameBufHint || maxFrame == 0 || maxFrame > maxH2FrameBufHint {
		return 0
	}
	return n + 9*((n-1)/int(maxFrame)+1)
}

// h2FrameBufSize is the capacity for a HEADERS block of headerLen bytes and
// dataLen bytes of DATA framed by maxFrame: what goes out now, not the whole
// body (celeris#893). 0 (no up-front size) when a length is out of range.
func h2FrameBufSize(headerLen, dataLen int, maxFrame uint32) int {
	if headerLen < 0 || headerLen > maxH2FrameBufHint {
		return 0
	}
	d := h2DataFramesLen(dataLen, maxFrame)
	if dataLen > 0 && d == 0 {
		return 0
	}
	return 9 + headerLen + d
}

// stageBody appends to frameBuf the sendLen bytes of DATA the flow-control
// windows let body send with its HEADERS (reserved by the caller). It returns
// the rest of body for finishBody, which runs after the frames are queued.
func (a *h2ResponseAdapter) stageBody(s *stream.Stream, frameBuf, body []byte, sendLen int, maxFrame uint32) ([]byte, []byte) {
	if sendLen > 0 {
		isEnd := sendLen == len(body)
		// RFC 7540 §4.2: fragment by peer's MAX_FRAME_SIZE.
		frameBuf = appendH2DataFragmented(frameBuf, s.ID, isEnd, body[:sendLen], maxFrame)
		if isEnd {
			return frameBuf, nil
		}
	} else {
		sendLen = 0
	}
	return frameBuf, body[sendLen:]
}

// finishBody deals with the part of a response body that the windows did not
// take, once the response's HEADERS and first DATA are in the write queue:
// it buffers it on the stream when the connection's outbound budget has room
// for it (celeris#893) and the stream may be buffered at all (not one that
// runs on the pool only because of the budget: TryBufferOutbound), and
// otherwise sends it itself (sendRest).
//
// The rest is buffered only after the HEADERS are queued, never before
// (celeris#903): the event loop can flush a stream's buffer at any moment, and
// through the queue its DATA follows whatever of the stream is already in it,
// but a buffer filled ahead of the HEADERS would let a WINDOW_UPDATE queue the
// DATA first. And the window may have opened while the handler buffered, a
// WINDOW_UPDATE having found nothing to flush: the handler then flushes its own
// buffer, so the credit is not left unused until the next WINDOW_UPDATE.
func (a *h2ResponseAdapter) finishBody(s *stream.Stream, rest []byte, maxFrame uint32) error {
	if s.TryBufferOutbound(rest, true) {
		if m := a.manager; m != nil && s.RunsOnPool() && m.WindowsOpen(s) {
			m.FlushOutbound(s, a.sendData)
		}
		return nil
	}
	return a.sendRest(s, rest, maxFrame)
}

// sendRest sends the part of a worker-pool handler's response body that the
// windows did not take and TryBufferOutbound did not buffer (celeris#893):
// the connection's outbound budget had no room, or the stream is a sync one
// on the pool only because of the budget. Its HEADERS are queued. It waits for
// the windows and sends what they allow, through the write queue, until the
// body is out: the handler blocks, as a net/http handler blocks in Write on
// flow control, instead of the connection copying past its budget. None of it
// is buffered, even once the budget has room again (see
// Stream.TryBufferOutbound).
//
// It gives up, sending nothing more, when the stream is reset or its
// connection closes. And it is bounded by the server's WriteTimeout as a
// minimum rate, the rule of every stream that waits for the peer's window
// (stream.AwaitSendWindowRate, celeris#1170): the client must let at least 64 KiB
// of the rest out per WriteTimeout window, with the carry-over, the connection's
// credit and the grace the rule gives; when it does not, the stream is reset with
// INTERNAL_ERROR, as net/http does at a stream's write deadline, and sendRest
// returns an error that wraps os.ErrDeadlineExceeded. Before celeris#1170 the
// bound was WriteTimeout in all from the first wait (#906), which cut a client
// that read at a healthy rate when the bytes ahead of this stream in its socket
// took longer. The bound is a timer of this handler's, so it holds when the event
// loop cannot run: on the native engines a sync handler waiting for this one (a
// lock it holds across this write, a coalesced call it leads) holds its loop until
// this handler returns; while a loop is stuck like that the wait is bounded by
// WriteTimeout in all, as before.
func (a *h2ResponseAdapter) sendRest(s *stream.Stream, rest []byte, maxFrame uint32) error {
	w := stream.SendWait{Loops: a.loops}
	gen := s.Gen()
	defer w.End(s, gen)
	for {
		if err := s.AwaitSendWindowRate(&w, len(rest)); err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				if err == stream.ErrAbortStall {
					// The stream's owner closed it (stream.AbortIntentUse, celeris#1759)
					// and the peer granted no window for the bound: reset it with CANCEL,
					// through the same one-reset path as a judged wait (nothing else will
					// end this response: it has no judge record to), and return as a
					// reset stream does. Cold: after a wait that returned an error.
					a.resetStreamOnceAbort(s)
					return nil
				}
				return nil // reset by the peer, or the connection closed
			}
			a.resetStreamOnce(s, http2.ErrCodeInternal)
			a.logWaitReset(s.ID, len(rest), &w)
			return waitRateError(s.ID, len(rest), "the response", a.writeTimeout, &w, err)
		}
		if n := h2ReserveSend(a.manager, s, len(rest)); n > 0 {
			a.manager.NoteWaitSent(s.ID, n)
			isEnd := n == len(rest)
			pooled := getH2FrameBuf()
			frameBuf := (*pooled)[:0]
			if need := h2DataFramesLen(n, maxFrame); cap(frameBuf) < need {
				frameBuf = make([]byte, 0, need)
			}
			frameBuf = appendH2DataFragmented(frameBuf, s.ID, isEnd, rest[:n], maxFrame)
			*pooled = frameBuf
			a.writeQueue.Enqueue(s.ID, pooled)
			if isEnd {
				return nil
			}
			rest = rest[n:]
		}
	}
}

// waitRateError is the error of a handler whose wait for the peer's window was
// judged not to make the minimum rate of WriteTimeout (wraps err, an
// os.ErrDeadlineExceeded).
func waitRateError(id uint32, left int, what string, wt time.Duration, w *stream.SendWait, err error) error {
	if w.BlockedLoop() {
		return fmt.Errorf("h2: stream %d reset: %d bytes of %s still waited for the peer's window after WriteTimeout (%v) while an event loop of the server was blocked: %w",
			id, left, what, wt, err)
	}
	return fmt.Errorf("h2: stream %d reset: %d bytes of %s still waited for the peer's window and the client did not take the minimum rate of WriteTimeout (%v per window): %w",
		id, left, what, wt, err)
}

// logWaitReset tells why a pool handler's wait was reset (Debug).
func (a *h2ResponseAdapter) logWaitReset(id uint32, left int, w *stream.SendWait) {
	if a.log == nil {
		return
	}
	reason := "rate"
	if w.BlockedLoop() {
		reason = "loop-blocked"
	}
	a.log.Debug("h2: pool handler wait reset", "stream", id, "reason", reason, "left", left, "write_timeout", a.writeTimeout)
}

// resetStreamOnce is resetStream for a wait that was judged: the stream is cancelled
// first, and the RST_STREAM goes only if this call cancelled it. A stream the peer
// reset between the verdict and here gets no second reset (RFC 9113 §5.1).
func (a *h2ResponseAdapter) resetStreamOnce(s *stream.Stream, code http2.ErrCode) {
	if !s.CancelFirst() {
		return
	}
	a.enqueueReset(s.ID, code)
}

// resetStreamOnceAbort is resetStreamOnce for the abort's own reset (CANCEL): the
// stream is marked as cancelled by it (Stream.CancelFirstAbort), so that Client.Close
// can tell it from the peer's reset and the judge's (celeris#1759).
func (a *h2ResponseAdapter) resetStreamOnceAbort(s *stream.Stream) {
	if !s.CancelFirstAbort() {
		return
	}
	a.enqueueReset(s.ID, http2.ErrCodeCancel)
}

// enqueueReset queues a RST_STREAM for stream id behind its frames.
func (a *h2ResponseAdapter) enqueueReset(id uint32, code http2.ErrCode) {
	var payload [4]byte
	binary.BigEndian.PutUint32(payload[:], uint32(code))
	pooled := getH2FrameBuf()
	*pooled = appendH2Frame((*pooled)[:0], h2FrameRSTStream, 0, id, payload[:])
	a.writeQueue.Enqueue(id, pooled)
}

// resetStream queues a RST_STREAM for s behind the frames s has queued (all of
// a stream's frames go to one shard, in order) and cancels s, so its handler's
// context is done and nothing more of it is sent. A pool handler cannot use
// the connection's writer, which belongs to the event loop.
func (a *h2ResponseAdapter) resetStream(s *stream.Stream, code http2.ErrCode) {
	var payload [4]byte
	binary.BigEndian.PutUint32(payload[:], uint32(code))
	pooled := getH2FrameBuf()
	*pooled = appendH2Frame((*pooled)[:0], h2FrameRSTStream, 0, s.ID, payload[:])
	a.writeQueue.Enqueue(s.ID, pooled)
	s.Cancel()
}

// ResetStream is the processor's reset of a stream whose handler is over
// without having finished its response (stream.Resetter, celeris#889).
func (a *h2ResponseAdapter) ResetStream(s *stream.Stream, code http2.ErrCode) {
	a.resetStream(s, code)
}

// resetStreamUse is resetStream for a StreamWriter, which may outlive its
// handler (celeris#904): it does nothing once gen is no longer the stream's
// use, so it neither sends a RST_STREAM for the object's next stream nor
// cancels that stream.
func (a *h2ResponseAdapter) resetStreamUse(s *stream.Stream, gen uint64, code http2.ErrCode) {
	if s.UseLock(gen) != nil {
		return
	}
	defer s.UseUnlock()
	a.resetStreamOnce(s, code)
}

// AbortWrite implements stream.WriteAborter: the stream's owner has decided it
// is over (a Close answer of the SSE package, celeris#1759). It sends nothing
// itself: it sets the stream's abort intent and wakes the Write parked for the
// peer's window (Stream.AbortIntentUse). That Write then waits only while the
// peer keeps granting window, so what is queued is flushed to a client that
// reads, as on HTTP/1.1; when the peer grants none for 2 s the wait returns
// stream.ErrAbortStall and WriteUse resets the stream with CANCEL (abortStalled),
// which is what ends a stream whose client has stopped, at WriteTimeout -1 too.
// A stream whose use is over (gen) is left alone.
func (a *h2ResponseAdapter) AbortWrite(s *stream.Stream, gen uint64) {
	s.AbortIntentUse(gen)
}

// abortStalled is WriteUse's end for a wait that returned stream.ErrAbortStall:
// the stream's owner closed it and the peer then granted no window for the
// bound. The reset is CANCEL (the stall judge's is INTERNAL_ERROR), guarded as
// every reset of a use (resetStreamUse: only the call that cancels the stream
// first sends it, so a stall verdict or the peer's own reset sends no second).
// The write returns the cancellation, as one woken by a reset does. It is not
// logged as a judged reset. Cold: reached only after a wait.
func (a *h2ResponseAdapter) abortStalled(s *stream.Stream, gen uint64) error {
	if s.UseLock(gen) == nil { // as resetStreamUse: nothing once the use is over
		a.resetStreamOnceAbort(s)
		s.UseUnlock()
	}
	return context.Canceled
}

// AbortReset implements stream.AbortResetReporter: whether the stream's
// cancellation is the abort's own reset (abortStalled, sendRest), not the peer's
// RST_STREAM or the stall judge's verdict.
func (a *h2ResponseAdapter) AbortReset(s *stream.Stream, gen uint64) bool {
	return s.AbortReset(gen)
}

// SendGoAway writes a GOAWAY frame via the shared writer.
// Called from the event loop under H2State.mu — no adapter mutex needed.
func (a *h2ResponseAdapter) SendGoAway(lastStreamID uint32, code http2.ErrCode, debug []byte) error {
	if err := a.writer.WriteGoAway(lastStreamID, code, debug); err != nil {
		return err
	}
	return a.writer.Flush()
}

func (a *h2ResponseAdapter) MarkStreamClosed(_ uint32) {}

func (a *h2ResponseAdapter) IsStreamClosed(_ uint32) bool {
	return false
}

// WriteRSTStreamPriority writes a RST_STREAM frame via the shared writer.
// Called from the event loop under H2State.mu.
func (a *h2ResponseAdapter) WriteRSTStreamPriority(streamID uint32, code http2.ErrCode) error {
	if err := a.writer.WriteRSTStream(streamID, code); err != nil {
		return err
	}
	return a.writer.Flush()
}

func (a *h2ResponseAdapter) CloseConn() error {
	return nil
}

func appendStatusLine(buf []byte, status int) []byte {
	switch status {
	case 200:
		return append(buf, statusLine200...)
	case 201:
		return append(buf, statusLine201...)
	case 204:
		return append(buf, statusLine204...)
	case 301:
		return append(buf, statusLine301...)
	case 302:
		return append(buf, statusLine302...)
	case 304:
		return append(buf, statusLine304...)
	case 400:
		return append(buf, statusLine400...)
	case 401:
		return append(buf, statusLine401...)
	case 403:
		return append(buf, statusLine403...)
	case 404:
		return append(buf, statusLine404...)
	case 500:
		return append(buf, statusLine500...)
	case 502:
		return append(buf, statusLine502...)
	case 503:
		return append(buf, statusLine503...)
	default:
		status = wireStatus(status)
		buf = append(buf, "HTTP/1.1 "...)
		buf = strconv.AppendInt(buf, int64(status), 10)
		buf = append(buf, ' ')
		buf = append(buf, statusText(status)...)
		return append(buf, crlf...)
	}
}

func statusCodeString(code int) string {
	switch code {
	case 200:
		return "200"
	case 201:
		return "201"
	case 204:
		return "204"
	case 301:
		return "301"
	case 302:
		return "302"
	case 304:
		return "304"
	case 400:
		return "400"
	case 401:
		return "401"
	case 403:
		return "403"
	case 404:
		return "404"
	case 500:
		return "500"
	case 502:
		return "502"
	case 503:
		return "503"
	default:
		return strconv.Itoa(wireStatus(code))
	}
}

// wireStatus keeps the status on the wire three digits: a status outside 100
// to 999 (a 0, say) goes out as 500.
func wireStatus(status int) int { return ctxkit.WireStatus(status) }

// statusText is the reason phrase of a status line: net/http's
// http.StatusText for every code it names, so the native engines answer with
// the text the std engine and net/http do (celeris#889 item 125: 405, 206, 408,
// 412, 416 and 429, among others, went out as "Unknown"). A code it has no text
// for keeps "Unknown", as before. The codes the hot path writes have pre-built
// lines (statusLine200 and the rest of that block) and never come here.
func statusText(code int) string {
	if s := http.StatusText(code); s != "" {
		return s
	}
	return "Unknown"
}

// h1 streaming support — h1ResponseAdapter implements stream.Streamer.

func (a *h1ResponseAdapter) WriteHeader(_ *stream.Stream, status int, headers [][2]string) error {
	// The first statement is the pre-Detach side's and what differs from it
	// after Detach; the body below is countedHeader's, unchanged.
	switch {
	case a.gate.Load()&gateSwapped == 0:
		return a.countedHeader(status, headers)
	default:
		// A detached request is the last on its connection (celeris#1768):
		// every final head written after Detach says Connection: close, and
		// an interim one (1xx, 101 among them) never does, also where the
		// request asked for the close.
		a.keepAlive = status < 200
	}
	// A final head was already sent (a 1xx may still be followed by the final
	// head; nothing may follow the final one): a second head would land in the
	// chunked body. std sends nothing and returns nil, so do we (celeris#1770).
	if a.streamBegun && !a.streamInterim {
		return nil
	}
	a.werr = nil
	status = wireStatus(status)
	noContent := status < 200 || status == 204 || status == 304
	if a.isHEAD { // two ifs: as one, the counted writer runs two more on every head
		if !noContent && declaredLength(headers) >= 0 {
			return a.headWithLength(status, headers)
		}
	}
	a.streamBegun, a.streamNoBody = true, a.isHEAD || noContent
	a.streamBroken = false
	a.streamInterim = status >= 100 && status < 200 && status != 101
	a.streamOpen = !a.streamNoBody
	a.streamDeclared, a.streamWritten = declaredLength(headers), 0
	buf := a.respBuf[:0]
	closing := a.closing(status, headers)
	if closing && (status >= 200 || status < 100) { // an interim head's Connection (101: Upgrade) is the handler's
		headers = withoutConnectionHeaders(headers)
	}
	buf = appendStatusLine(buf, status)
	buf = appendCachedDate(buf)
	if !noContent { // RFC 9112 section 6.1: not on a 1xx, 204 or 304
		buf = append(buf, "transfer-encoding: chunked\r\n"...)
	}
	for _, h := range headers {
		// A chunked head carries no content-length (RFC 9112 section 6.2: a
		// sender must not send both), and a 1xx or 204 head never does (RFC 9110
		// section 8.6); a 304 may keep one. The declared length is still held to
		// at the handler's return (streamDeclared). celeris#1770.
		if status != 304 && len(h[0]) == len("content-length") && strings.EqualFold(h[0], "content-length") {
			continue
		}
		// The writer frames the body: a Transfer-Encoding of the caller's, in any
		// spelling, is not sent.
		if len(h[0]) == len("transfer-encoding") && h[0][0]|0x20 == 't' && strings.EqualFold(h[0], "transfer-encoding") {
			continue
		}
		if isDateName(h[0]) {
			buf, h[0] = dropDateLine(buf), "date"
		}
		// Same invariant as WriteResponse: headers reach this path
		// pre-validated by celeris.Context's Set methods.
		buf = append(buf, h[0]...)
		buf = append(buf, ": "...)
		buf = append(buf, h[1]...)
		buf = append(buf, crlf...)
	}
	if closing {
		buf = append(buf, "connection: close\r\n"...)
	}
	buf = append(buf, crlf...)
	a.respBuf = buf
	// Asked with the size of the head, as Write is with its chunk: a head that
	// would take the response held unsent past the engine's limit is not staged.
	if err := a.askWriteErr(len(buf)); err != nil {
		return err
	}
	a.write(buf)
	return a.askWriteErr(0)
}

// countedHeader is WriteHeader on the pre-Detach side: the same body, counted
// (see the stream gate).
func (a *h1ResponseAdapter) countedHeader(status int, headers [][2]string) error {
	if a.enterStream() {
		defer a.leaveStream()
	}
	// As WriteHeader: a second head after the final one sends nothing.
	if a.streamBegun && !a.streamInterim {
		return nil
	}
	a.werr = nil
	status = wireStatus(status)
	noContent := status < 200 || status == 204 || status == 304
	if a.isHEAD { // two ifs: as one, the counted writer runs two more on every head
		if !noContent && declaredLength(headers) >= 0 {
			return a.headWithLength(status, headers)
		}
	}
	a.streamBegun, a.streamNoBody = true, a.isHEAD || noContent
	a.streamBroken = false
	a.streamInterim = status >= 100 && status < 200 && status != 101
	a.streamOpen = !a.streamNoBody
	a.streamDeclared, a.streamWritten = declaredLength(headers), 0
	buf := a.respBuf[:0]
	closing := a.closing(status, headers)
	if closing && (status >= 200 || status < 100) { // an interim head's Connection (101: Upgrade) is the handler's
		headers = withoutConnectionHeaders(headers)
	}
	buf = appendStatusLine(buf, status)
	buf = appendCachedDate(buf)
	if !noContent { // RFC 9112 section 6.1: not on a 1xx, 204 or 304
		buf = append(buf, "transfer-encoding: chunked\r\n"...)
	}
	for _, h := range headers {
		// A chunked head carries no content-length (RFC 9112 section 6.2: a
		// sender must not send both), and a 1xx or 204 head never does (RFC 9110
		// section 8.6); a 304 may keep one. The declared length is still held to
		// at the handler's return (streamDeclared). celeris#1770.
		if status != 304 && len(h[0]) == len("content-length") && strings.EqualFold(h[0], "content-length") {
			continue
		}
		// The writer frames the body: a Transfer-Encoding of the caller's, in any
		// spelling, is not sent.
		if len(h[0]) == len("transfer-encoding") && h[0][0]|0x20 == 't' && strings.EqualFold(h[0], "transfer-encoding") {
			continue
		}
		if isDateName(h[0]) {
			buf, h[0] = dropDateLine(buf), "date"
		}
		// Same invariant as WriteResponse: headers reach this path
		// pre-validated by celeris.Context's Set methods.
		buf = append(buf, h[0]...)
		buf = append(buf, ": "...)
		buf = append(buf, h[1]...)
		buf = append(buf, crlf...)
	}
	if closing {
		buf = append(buf, "connection: close\r\n"...)
	}
	buf = append(buf, crlf...)
	a.respBuf = buf
	// Asked with the size of the head, as Write is with its chunk: a head that
	// would take the response held unsent past the engine's limit is not staged.
	if err := a.askWriteErr(len(buf)); err != nil {
		return err
	}
	a.write(buf)
	return a.askWriteErr(0)
}

// UnsentUse implements stream.DrainStreamer: the response bytes the engine
// holds unsent, which the engine's write-error query reports (0 when none is
// installed, as with a test recorder).
func (a *h1ResponseAdapter) UnsentUse(_ *stream.Stream, _ uint64) int {
	if q, ok := a.writeErr.(DrainQuery); ok {
		return q.Unsent()
	}
	return 0
}

// WaitDrainUse implements stream.DrainStreamer: it waits as the engine's query
// does, ErrWaitBeforeDetach before Detach, ErrWaitOnLoop on an event loop,
// and returns nil at once when no query is installed.
func (a *h1ResponseAdapter) WaitDrainUse(ctx context.Context, _ *stream.Stream, _ uint64, maxUnsent int) error {
	if q, ok := a.writeErr.(DrainQuery); ok {
		return q.WaitDrain(ctx, maxUnsent)
	}
	return nil
}

// askWriteErr is what a streaming call returns from the engine's query
// (H1State.SetWriteErrQuery) about to stage n bytes (0: after the write hook
// ran, or to ask the state only), kept for the rest of the response. With no
// query installed it is nil, as the hook alone always was.
func (a *h1ResponseAdapter) askWriteErr(n int) (err error) {
	// One result and one return: the form the compiler inlines (a streamed
	// response asks six times).
	if a.writeErr != nil {
		if err = a.writeErr.StreamWriteErr(n); err != nil {
			a.werr = err
		}
	}
	return
}

// The stream gate: what lets a call on the StreamWriter that is inside WriteHeader,
// Write or Close while Context.Detach swaps the adapter finish on one side or the
// other, never both. The supported order on the native HTTP/1 engines is the one
// the StreamWriter godoc gives: call Detach BEFORE starting a goroutine that uses
// the StreamWriter. The order "take the writer, start a goroutine, then Detach" is
// the std engine's (Detach waits for the goroutine there); on the native engines
// it is not supported, and the gate only keeps it from corrupting the connection's
// buffer (the #1577 rigs and TestDetachAfterTakingTheWriterWhileAWriteIsParked run
// it on purpose). Nothing built on the gate (the answer to a Close, the done answer)
// is promised for it.
//
// Context.Detach swaps four things on the adapter (switchStream): the write hook,
// the write-error query, the chunk scratch and the flag that shrinks it. A
// goroutine that is inside WriteHeader, Write or Close then reads them.
// Before Detach the write hook only appends to the connection's send buffer
// and holds no lock; after it the hook is the engine's guarded one, which
// locks detachMu. A stale hook that kept running beside the guarded one would
// append to the same buffer unlocked, so the swap has to exclude a call in
// flight, not only make the reads atomic.
//
// gate counts the calls that run on the hook's pre-Detach side (gateCount) and
// carries two flags. gateClosing: a swap has begun, no new call enters the
// pre-Detach side, and the swap waits for the calls inside to leave. gateSwapped:
// the swap is done and the adapter is detached; a call neither counts nor locks,
// it reads fields that nothing writes any more, ordered by the load that saw the
// flag. A call that finds the gate closing waits for the swap to end and then
// takes the new side, so a write that races with Detach goes through the old
// hook (and finishes before the swap) or through the new one, never both.
//
// The gate is one word in the padding after hijacked: a sync.Mutex is
// two words and would move the fields behind it, H1State's among them.
//
// Every write to the word after the adapter is allocated is an atomic
// read-modify-write, so none of them can lose another: the count is changed
// only by an Add of +1 and the Add of -1 that the same call makes for it, and
// the flags only by an Or or an And that leaves the count bits as they are
// (releaseStream says why the roll-back must not store).
//
// WriteHeader, Write and Close carry their body twice: after the test of
// gateSwapped, where the detached side runs it as it ran before the gate, with
// one load more and no other frame; and in countedHeader, countedChunk and
// countedClose, which hold the count, its deferred leave (open-coded) and the
// body in one frame. TestStreamBodiesAreOneCopy1577 holds the copies equal.
// Flush is not counted: before Detach it returns werr, which Detach never
// writes, and it stages no bytes and asks no query, so it has nothing to
// order against the swap.
const (
	gateCount   = 1<<30 - 1
	gateClosing = 1 << 30
	gateSwapped = 1 << 31
)

// enterStream counts a call that found the adapter not yet detached (WriteHeader,
// Write and Close look at gateSwapped first, inline, so that a call on the
// detached side costs one load). It reports whether the call is counted: it runs
// on the pre-Detach side and must be ended with leaveStream (deferred, so that a
// panic out of the hook cannot leave the count up, which a swap would wait on
// for good). False: the swap finished in between, the adapter is detached, and
// there is nothing to leave.
func (a *h1ResponseAdapter) enterStream() bool {
	if a.gate.Add(1)&gateClosing == 0 {
		return true
	}
	return a.enterStreamSlow()
}

// enterStreamSlow: a swap has closed the gate. The count taken is given back (a
// swap that is waiting for the calls inside must not wait for this one), and the
// call waits for the swap to end: for the detached side, or, if the swap was the
// roll-back of a Detach that panicked, for the gate to open again.
func (a *h1ResponseAdapter) enterStreamSlow() bool {
	a.gate.Add(^uint32(0))
	for n := 0; ; n++ {
		g := a.gate.Load()
		if g&gateSwapped != 0 {
			return false
		}
		if g&gateClosing == 0 {
			if a.gate.Add(1)&gateClosing == 0 {
				return true
			}
			a.gate.Add(^uint32(0))
		}
		gateWait(n)
	}
}

func (a *h1ResponseAdapter) leaveStream() {
	a.gate.Add(^uint32(0))
}

// gateWait is the pause of the loops above and of holdStream between two looks
// at the gate: it gives the goroutine that is being waited for the processor
// (GOMAXPROCS may be 1), and after a while sleeps, so that waiting for a long
// append (one chunk of a large Write is copied twice) does not burn a core.
func gateWait(n int) {
	if n < 64 {
		runtime.Gosched()
		return
	}
	time.Sleep(20 * time.Microsecond)
}

// holdStream closes the gate (no new call enters the pre-Detach side) and waits
// for the calls inside to leave. They run only the pre-Detach hook and query,
// and neither can park (see H1State.HoldStream), so the wait ends. A call that is
// already on the detached side (gateSwapped) is not counted and not waited for;
// the engines never hold a gate that has it, since only the release that ends
// their one hold sets it and a Detach that completed is not run again. Holding
// twice is holding once.
func (a *h1ResponseAdapter) holdStream() {
	a.gate.Or(gateClosing)
	for n := 0; a.gate.Load()&gateCount != 0; n++ {
		gateWait(n)
	}
}

// switchStream installs the hook and the query, under holdStream.
func (a *h1ResponseAdapter) switchStream(write func([]byte), q WriteErrQuery) {
	a.write = write
	a.writeErr = q
	// The stream is detached from here on: its writer lives as long as the
	// connection, so it keeps a small chunk scratch at most (a broadcast of one
	// large event must not pin a large buffer on every connection).
	a.scratchDetached = true
	if cap(a.chunkBuf) > chunkScratchKeep {
		a.chunkBuf = nil
	}
}

// releaseStream ends holdStream: detached publishes the detached side (what
// switchStream installed, ordered by the load of gateSwapped that every call
// makes first); not detached (the roll-back of a Detach that panicked) opens the
// pre-Detach side again.
//
// The roll-back clears the two flags and keeps the count. During the hold a call
// that arrives still adds 1 (enterStream) before it sees gateClosing and gives
// the 1 back (enterStreamSlow): the word holds that transient count between the
// two adds. A Store(0) landing between them would lose it, and the call's
// give-back would then wrap the word to 0xFFFFFFFF: gateSwapped and gateClosing
// set with a count that never drains, so every later call would skip the count
// and the next Detach on the connection would wait for good (on the loop thread
// in sync mode). Each count is given back by the call that took it, so the
// release touches only the flag bits.
func (a *h1ResponseAdapter) releaseStream(detached bool) {
	if detached {
		a.gate.Or(gateSwapped)
	} else {
		a.gate.And(gateCount)
	}
}

// maxChunkScratch bounds a connection's chunk scratch buffer: a chunk that
// needs more is framed in a buffer of its own, as a chunk always was.
const maxChunkScratch = 64 << 10

// maxChunkData is the most data one chunk carries.
const maxChunkData = 1 << 30

// chunkScratchKeep is the largest chunk scratch kept when a handler that
// streamed returns without detaching: a connection that goes on to serve other
// requests does not hold a large one.
const chunkScratchKeep = 4 << 10

// headResponse reports whether the response being written has no body: the one
// WriteHeader began (a HEAD's, or a status with no content), if it has begun
// one, else the request the adapter holds.
func (a *h1ResponseAdapter) headResponse() bool {
	if a.streamBegun {
		return a.streamNoBody
	}
	return a.isHEAD
}

func (a *h1ResponseAdapter) Write(_ *stream.Stream, data []byte) error {
	if a.gate.Load()&gateSwapped == 0 {
		return a.countedChunk(data)
	}
	// RFC 9110 §9.3.2: a HEAD response has no content. WriteHeader sent
	// the header block (transfer-encoding: chunked says what a GET would
	// get); a chunk here would be read as the start of the next response
	// on the connection. Nor after the response was ended (Close): a chunk
	// behind the last chunk is no chunk.
	if a.headResponse() || (a.streamBegun && !a.streamOpen) {
		return nil
	}
	// The engine refused an earlier write of this response, or the conn is
	// gone: stage nothing more behind it.
	if a.werr != nil {
		return a.werr
	}
	// A zero-length chunk is the last chunk (RFC 9112 §7.1): an empty Write
	// sends nothing, as net/http's does, and Close ends the response.
	if len(data) == 0 {
		return nil
	}
	// A chunk of more than 1 GiB goes out as several, so that the size of the
	// buffer that frames one cannot overflow.
	for len(data) > maxChunkData {
		if err := a.streamChunk(data[:maxChunkData]); err != nil {
			return err
		}
		data = data[maxChunkData:]
	}
	// Chunked transfer encoding: hex(len)\r\n data \r\n, built in the
	// connection's scratch (see chunkBuf).
	limit := maxChunkScratch
	if a.scratchDetached {
		limit = chunkScratchKeep
	}
	var chunk []byte
	n := len(data)
	if n <= limit-20 {
		if need := n + 20; cap(a.chunkBuf) < need {
			a.chunkBuf = make([]byte, 0, 1<<bits.Len(uint(need-1)))
		}
		chunk = a.chunkBuf[:0]
		chunk = strconv.AppendInt(chunk, int64(n), 16)
		chunk = append(chunk, '\r', '\n')
		if err := a.askWriteErr(len(chunk) + n + len(crlf)); err != nil {
			return err
		}
		chunk = append(chunk, data...)
	} else {
		// Framed in a buffer of its own, grown from the prefix by append, which
		// does not zero the bytes the copy overwrites (make would).
		if cap(a.chunkBuf) < 32 {
			a.chunkBuf = make([]byte, 0, 32)
		}
		prefix := strconv.AppendInt(a.chunkBuf[:0], int64(n), 16)
		prefix = append(prefix, '\r', '\n')
		if err := a.askWriteErr(len(prefix) + n + len(crlf)); err != nil {
			return err
		}
		chunk = append(prefix[:len(prefix):len(prefix)], data...)
	}
	chunk = append(chunk, crlf...)
	a.write(chunk)
	a.streamWritten += int64(n)
	// And again after the hook: a detached conn's hook refuses a write whose
	// backlog is over the limit, and drops it.
	return a.askWriteErr(0)
}

// countedChunk is Write on the pre-Detach side: the same body, counted (see the
// stream gate).
func (a *h1ResponseAdapter) countedChunk(data []byte) error {
	if a.enterStream() {
		defer a.leaveStream()
	}
	// RFC 9110 §9.3.2: a HEAD response has no content. WriteHeader sent
	// the header block (transfer-encoding: chunked says what a GET would
	// get); a chunk here would be read as the start of the next response
	// on the connection. Nor after the response was ended (Close): a chunk
	// behind the last chunk is no chunk.
	if a.headResponse() || (a.streamBegun && !a.streamOpen) {
		return nil
	}
	// The engine refused an earlier write of this response, or the conn is
	// gone: stage nothing more behind it.
	if a.werr != nil {
		return a.werr
	}
	// A zero-length chunk is the last chunk (RFC 9112 §7.1): an empty Write
	// sends nothing, as net/http's does, and Close ends the response.
	if len(data) == 0 {
		return nil
	}
	// A chunk of more than 1 GiB goes out as several, so that the size of the
	// buffer that frames one cannot overflow.
	for len(data) > maxChunkData {
		if err := a.streamChunk(data[:maxChunkData]); err != nil {
			return err
		}
		data = data[maxChunkData:]
	}
	// Chunked transfer encoding: hex(len)\r\n data \r\n, built in the
	// connection's scratch (see chunkBuf).
	limit := maxChunkScratch
	if a.scratchDetached {
		limit = chunkScratchKeep
	}
	var chunk []byte
	n := len(data)
	if n <= limit-20 {
		if need := n + 20; cap(a.chunkBuf) < need {
			a.chunkBuf = make([]byte, 0, 1<<bits.Len(uint(need-1)))
		}
		chunk = a.chunkBuf[:0]
		chunk = strconv.AppendInt(chunk, int64(n), 16)
		chunk = append(chunk, '\r', '\n')
		if err := a.askWriteErr(len(chunk) + n + len(crlf)); err != nil {
			return err
		}
		chunk = append(chunk, data...)
	} else {
		// Framed in a buffer of its own, grown from the prefix by append, which
		// does not zero the bytes the copy overwrites (make would).
		if cap(a.chunkBuf) < 32 {
			a.chunkBuf = make([]byte, 0, 32)
		}
		prefix := strconv.AppendInt(a.chunkBuf[:0], int64(n), 16)
		prefix = append(prefix, '\r', '\n')
		if err := a.askWriteErr(len(prefix) + n + len(crlf)); err != nil {
			return err
		}
		chunk = append(prefix[:len(prefix):len(prefix)], data...)
	}
	chunk = append(chunk, crlf...)
	a.write(chunk)
	a.streamWritten += int64(n)
	// And again after the hook: a detached conn's hook refuses a write whose
	// backlog is over the limit, and drops it.
	return a.askWriteErr(0)
}

// streamChunk is the body of Write once more, with neither the gate's test nor
// a count, for the pieces of a chunk over maxChunkData: they are written inside
// the call that holds the count, or on the detached side, and a second count
// inside the first would hold off a swap that waits for the first.
func (a *h1ResponseAdapter) streamChunk(data []byte) error {
	// RFC 9110 §9.3.2: a HEAD response has no content. WriteHeader sent
	// the header block (transfer-encoding: chunked says what a GET would
	// get); a chunk here would be read as the start of the next response
	// on the connection. Nor after the response was ended (Close): a chunk
	// behind the last chunk is no chunk.
	if a.headResponse() || (a.streamBegun && !a.streamOpen) {
		return nil
	}
	// The engine refused an earlier write of this response, or the conn is
	// gone: stage nothing more behind it.
	if a.werr != nil {
		return a.werr
	}
	// A zero-length chunk is the last chunk (RFC 9112 §7.1): an empty Write
	// sends nothing, as net/http's does, and Close ends the response.
	if len(data) == 0 {
		return nil
	}
	// A chunk of more than 1 GiB goes out as several, so that the size of the
	// buffer that frames one cannot overflow.
	for len(data) > maxChunkData {
		if err := a.streamChunk(data[:maxChunkData]); err != nil {
			return err
		}
		data = data[maxChunkData:]
	}
	// Chunked transfer encoding: hex(len)\r\n data \r\n, built in the
	// connection's scratch (see chunkBuf).
	limit := maxChunkScratch
	if a.scratchDetached {
		limit = chunkScratchKeep
	}
	var chunk []byte
	n := len(data)
	if n <= limit-20 {
		if need := n + 20; cap(a.chunkBuf) < need {
			a.chunkBuf = make([]byte, 0, 1<<bits.Len(uint(need-1)))
		}
		chunk = a.chunkBuf[:0]
		chunk = strconv.AppendInt(chunk, int64(n), 16)
		chunk = append(chunk, '\r', '\n')
		if err := a.askWriteErr(len(chunk) + n + len(crlf)); err != nil {
			return err
		}
		chunk = append(chunk, data...)
	} else {
		// Framed in a buffer of its own, grown from the prefix by append, which
		// does not zero the bytes the copy overwrites (make would).
		if cap(a.chunkBuf) < 32 {
			a.chunkBuf = make([]byte, 0, 32)
		}
		prefix := strconv.AppendInt(a.chunkBuf[:0], int64(n), 16)
		prefix = append(prefix, '\r', '\n')
		if err := a.askWriteErr(len(prefix) + n + len(crlf)); err != nil {
			return err
		}
		chunk = append(prefix[:len(prefix):len(prefix)], data...)
	}
	chunk = append(chunk, crlf...)
	a.write(chunk)
	a.streamWritten += int64(n)
	// And again after the hook: a detached conn's hook refuses a write whose
	// backlog is over the limit, and drops it.
	return a.askWriteErr(0)
}

// declaredInvalid is the declared length of a response whose content-length
// cannot be held to: not a plain number, or given more than once.
const declaredInvalid = -2

// headWithLength is WriteHeader for a HEAD answer given one Content-Length:
// the head keeps it, the size a GET would have (RFC 9110 section 9.3.2), has no
// chunked framing and starts no body (celeris#1770). status is a final one that
// may have content. Out of line, so that every other head is built as if this
// were not there.
//
//go:noinline
func (a *h1ResponseAdapter) headWithLength(status int, headers [][2]string) error {
	a.streamBegun, a.streamNoBody = true, true
	a.streamBroken, a.streamInterim, a.streamOpen = false, false, false
	a.streamDeclared, a.streamWritten = declaredLength(headers), 0
	closing := a.closing(status, headers)
	if closing {
		headers = withoutConnectionHeaders(headers)
	}
	buf := appendStatusLine(a.respBuf[:0], status)
	buf = appendCachedDate(buf)
	for _, h := range headers {
		// The writer frames the body: a Transfer-Encoding of the caller's, in any
		// spelling, is not sent.
		if len(h[0]) == len("transfer-encoding") && h[0][0]|0x20 == 't' && strings.EqualFold(h[0], "transfer-encoding") {
			continue
		}
		if isDateName(h[0]) {
			buf, h[0] = dropDateLine(buf), "date"
		}
		buf = append(buf, h[0]...)
		buf = append(buf, ": "...)
		buf = append(buf, h[1]...)
		buf = append(buf, crlf...)
	}
	if closing {
		buf = append(buf, "connection: close\r\n"...)
	}
	buf = append(buf, crlf...)
	a.respBuf = buf
	// As in WriteHeader: asked with the size of the head.
	if err := a.askWriteErr(len(buf)); err != nil {
		return err
	}
	a.write(buf)
	return a.askWriteErr(0)
}

// declaredLength is the content-length the headers of a streamed response
// declare: -1 for none, declaredInvalid for one that cannot be held to (not
// all digits, too long for an int64, or several fields).
func declaredLength(headers [][2]string) int64 {
	declared := int64(-1)
	for _, h := range headers {
		if len(h[0]) != len("content-length") || !strings.EqualFold(h[0], "content-length") {
			continue
		}
		if declared != -1 {
			return declaredInvalid
		}
		v := strings.TrimSpace(h[1])
		if v == "" || len(v) > 18 {
			return declaredInvalid
		}
		declared = 0
		for i := 0; i < len(v); i++ {
			if v[i] < '0' || v[i] > '9' {
				return declaredInvalid
			}
			declared = declared*10 + int64(v[i]-'0')
		}
	}
	return declared
}

// streamComplete reports whether the streamed response that is under way has
// every byte its headers declared, if they declared any: the condition for
// ending it at the handler's return (a body that is not as long as declared is
// cut, not ended: the last chunk would make it look whole).
func (a *h1ResponseAdapter) streamComplete() bool {
	return a.streamDeclared == -1 || a.streamDeclared == a.streamWritten
}

// Flush has nothing to send: the write hook does not hold bytes back for it
// (on the native engines before Detach they wait for the handler to return,
// which a Flush cannot change, see StreamWriter.Flush). Before Detach it
// returns only the error an earlier WriteHeader, Write or Close already
// latched: it takes no count and asks no query, so a connection the engine has
// torn down since the last Write is reported by the next Write or Close, not by
// this Flush. After Detach it reports what the engine says of the connection,
// as Write does.
func (a *h1ResponseAdapter) Flush(_ *stream.Stream) error {
	if a.gate.Load()&gateSwapped == 0 {
		return a.werr
	}
	if a.werr != nil {
		return a.werr
	}
	return a.askWriteErr(0)
}

func (a *h1ResponseAdapter) Close(_ *stream.Stream) error {
	if a.gate.Load()&gateSwapped == 0 {
		return a.countedClose()
	}
	// A Close with no WriteHeader before it has no last chunk to send: the
	// answer to it is the empty 200 that StreamWriter.Close writes first, through
	// AnswerEmptyOnClose, when this response is the handler's to answer, and a
	// response that another path wrote whole has nothing to end. Not a bare last
	// chunk, which a client reads as the start of the next response
	// (celeris#1766).
	if !a.streamBegun && a.streamWritten == 0 {
		return a.werr
	}
	// A response with no body (HEAD, 1xx, 204, 304) has no last chunk (see
	// Write), and one that is already ended is not ended twice.
	if a.headResponse() || (a.streamBegun && !a.streamOpen) {
		return nil
	}
	a.streamOpen = false
	if a.werr != nil {
		return a.werr
	}
	// The last chunk is asked for like any other write: one that would take
	// the response past the engine's limit is not staged, so a Close never
	// stages bytes and reports them refused.
	last := []byte("0\r\n\r\n")
	if err := a.askWriteErr(len(last)); err != nil {
		return err
	}
	a.write(last)
	if !a.streamBegun {
		a.streamWritten = 0 // a bare chunk's last chunk: main's wire; a second Close stages nothing
	}
	return a.askWriteErr(0)
}

// countedClose is Close on the pre-Detach side: the same body, counted (see the
// stream gate).
func (a *h1ResponseAdapter) countedClose() error {
	if a.enterStream() {
		defer a.leaveStream()
	}
	// A Close with no WriteHeader before it has no last chunk to send: the
	// answer to it is the empty 200 that StreamWriter.Close writes first, through
	// AnswerEmptyOnClose, when this response is the handler's to answer, and a
	// response that another path wrote whole has nothing to end. Not a bare last
	// chunk, which a client reads as the start of the next response
	// (celeris#1766).
	if !a.streamBegun && a.streamWritten == 0 {
		return a.werr
	}
	// A response with no body (HEAD, 1xx, 204, 304) has no last chunk (see
	// Write), and one that is already ended is not ended twice.
	if a.headResponse() || (a.streamBegun && !a.streamOpen) {
		return nil
	}
	a.streamOpen = false
	if a.werr != nil {
		return a.werr
	}
	// The last chunk is asked for like any other write: one that would take
	// the response past the engine's limit is not staged, so a Close never
	// stages bytes and reports them refused.
	last := []byte("0\r\n\r\n")
	if err := a.askWriteErr(len(last)); err != nil {
		return err
	}
	a.write(last)
	if !a.streamBegun {
		a.streamWritten = 0 // a bare chunk's last chunk: main's wire; a second Close stages nothing
	}
	return a.askWriteErr(0)
}

// ResponseTaken implements stream.EmptyAnswerCloser: the first StreamWriter of a
// request was taken, so the body count of the connection's earlier response (a
// begun one, or a bare chunk that was never closed) is not this request's: the
// count is what AnswerPending reads as "a byte was staged" (celeris#1766). One
// plain store, once per streamed request, off the Write path and off every
// request that takes no writer.
func (a *h1ResponseAdapter) ResponseTaken() { a.streamWritten = 0 }

// AnswerPending implements stream.EmptyAnswerCloser: whether the response has not
// begun (no WriteHeader and no answer), and whether the writer is on the
// detached side of its connection (the stream gate has swapped: a detached
// connection serves one response). The writer's own state, plain reads, nothing
// built: it is what every Close of a native HTTP/1 StreamWriter asks first, and a
// response that began (an SSE stream, a chunked body) ends the question there.
func (a *h1ResponseAdapter) AnswerPending() (pending, detached bool) {
	// Not begun, and no byte of the response staged: a Write with no WriteHeader
	// stages a bare chunk and leaves streamBegun false, and an answer behind it
	// would be a second head in the middle of a body (main's wire: the chunk alone,
	// and the last chunk if the writer is closed). streamWritten is the body bytes
	// the chunk path already counts; it is reset by every WriteHeader and by
	// ResponseTaken, at a request's first take of a writer, so it is not another
	// request's.
	// An interim (1xx) head alone does not begin it: the final answer is still
	// owed, and goes out with the handler's headers (celeris#1788).
	return (!a.streamBegun || a.streamInterim && !a.streamBroken) && a.streamWritten == 0, a.gate.Load()&gateSwapped != 0
}

// AnswerEmptyOnClose implements stream.EmptyAnswerCloser (celeris#1766): the
// answer to a Close made before any WriteHeader, to the done of a detached
// request that never began its response, and to the return of a handler that
// took a writer and sent nothing. The caller (StreamWriter.Close)
// builds it as handler.go's handler-return path does, for a handler that sent
// nothing (status 200 and emptyAnswerHeaders: the handler's own headers, and a
// content-length of 0, or the declared one for a HEAD), and this writes it through
// WriteResponse, whole, and marks the response ended: begun, with no body and no
// last chunk to send, so the handler's return writes nothing more and a later
// Write, Flush or Close finds the response ended. A response that has begun
// (WriteHeader was called) is left to Close. The 64 MiB limit is asked for like any
// other write: an answer that would take the unsent bytes past it is not staged,
// the error is returned, and the response is still marked ended (a second Close
// returns nil and stages nothing). closeConn (a detached connection, which serves
// one response) clears keepAlive first, so that the head carries Connection: close
// (closing(), as for any response of a closing connection). Cold.
func (a *h1ResponseAdapter) AnswerEmptyOnClose(_ *stream.Stream, status int, headers [][2]string, closeConn bool) (bool, error) {
	if a.gate.Load()&gateSwapped == 0 {
		// The pre-Detach side counts itself like countedClose does.
		if a.enterStream() {
			defer a.leaveStream()
		}
	}
	// Begun by a final head (or one that a failure broke off); after interim
	// heads only, the answer is still owed (AnswerPending).
	if a.streamBegun && (!a.streamInterim || a.streamBroken) || a.streamWritten != 0 {
		return false, nil
	}
	a.streamBegun, a.streamNoBody, a.streamOpen = true, true, false
	a.streamInterim, a.streamBroken = false, false
	a.streamDeclared, a.streamWritten = 0, 0
	if a.werr != nil {
		return true, a.werr
	}
	// The head is asked for before it is staged, like any write: its size is bounded
	// by the fixed part of an empty answer plus every header it carries (the
	// handler's own headers are in it: a 300-byte one counts).
	if err := a.askWriteErr(emptyAnswerBound(headers)); err != nil {
		return true, err
	}
	if closeConn || a.gate.Load()&gateSwapped != 0 {
		// A detached connection serves one response: its answer says so.
		a.keepAlive = false
	}
	_ = a.WriteResponse(nil, status, headers, nil)
	return true, a.askWriteErr(0)
}

// AnswerFailureOnDone implements stream.FailureAnswerer: AnswerEmptyOnClose
// with a body, for a detached connection only. Nothing is staged on a
// connection that is gone or that refuses the bytes.
func (a *h1ResponseAdapter) AnswerFailureOnDone(status int, headers [][2]string, body []byte) bool {
	if a.streamBegun && (!a.streamInterim || a.streamBroken) || a.streamWritten != 0 {
		return false
	}
	a.streamBegun, a.streamNoBody, a.streamOpen = true, true, false
	a.streamInterim, a.streamBroken = false, false
	a.streamDeclared, a.streamWritten = 0, 0
	if a.werr != nil || a.askWriteErr(emptyAnswerBound(headers)+len(body)) != nil {
		return true
	}
	a.keepAlive = false // a detached connection serves one response
	_ = a.WriteResponse(nil, status, headers, body)
	_ = a.askWriteErr(0)
	return true
}

// emptyAnswerFixed is the fixed part of an empty answer's head, with room to
// spare: status line, date, content-length, connection: close, the blank line.
const emptyAnswerFixed = 128

// emptyAnswerBound is an upper bound of the answer's size for askWriteErr: the
// fixed part and, for every header the answer carries, its name, its value and
// the ": " and CRLF around them. An upper bound, not the exact length (the head
// is built by WriteResponse, which writes it whole): the query may refuse within
// a header's size of the limit, never past it (celeris#884: a Close never stages
// bytes it reports refused).
func emptyAnswerBound(headers [][2]string) int {
	n := emptyAnswerFixed
	for _, h := range headers {
		n += len(h[0]) + len(h[1]) + 4
	}
	return n
}

// CompleteDetached implements stream.DoneCompleter (celeris#1770): the rule
// handleH1Request applies at the return of a handler that is not detached, for a
// detached one, once its handler has returned and done was called. The final
// answer owed after interim ones, the last chunk, or, for a response that is
// cut, nothing and false. A response that was ended, or has no body, is whole.
// Only on the detached side of the connection: before the swap the handler's
// return ends the response. Cold.
func (a *h1ResponseAdapter) CompleteDetached(s *stream.Stream, failed bool) bool {
	if a.gate.Load()&gateSwapped == 0 || !a.streamBegun {
		return true
	}
	if a.streamInterim {
		if failed || a.streamBroken {
			return false
		}
		a.keepAlive = false // a detached connection serves one response
		a.streamInterim = false
		return a.WriteResponse(s, 200, [][2]string{{"content-length", "0"}}, nil) == nil && a.askWriteErr(0) == nil
	}
	if !a.streamOpen {
		return true
	}
	if failed || a.streamBroken || !a.streamComplete() {
		a.streamOpen = false
		return false
	}
	return a.Close(s) == nil
}

// NeedsEmptyAnswer marks this writer as the native HTTP/1 engines': they send
// nothing for a handler that returns without answering, so the router answers
// for it (an empty 200); net/http's and HTTP/2's own writers do not have it.
func (a *h1ResponseAdapter) NeedsEmptyAnswer() {}

// FailResponse records that the handler failed after its streamed response was
// under way, with the failure swallowed above the engine (the router recovers a
// panic and answers an error with a 500 only when nothing was sent): the
// response is not whole, so it is not ended at the handler's return, and the
// connection is closed instead (handleH1Request), as a client of net/http sees
// a handler that panics after its headers. The HTTP/1.1 form of the reset the
// HTTP/2 processor sends (celeris#889).
func (a *h1ResponseAdapter) FailResponse() {
	a.streamBroken = true
}

// h2 streaming support — h2ResponseAdapter implements stream.Streamer.
// Streaming methods use goroutine-local encoders and the write queue,
// matching the WriteResponse path for async handler safety.

func (a *h2ResponseAdapter) WriteHeader(s *stream.Stream, status int, headers [][2]string) error {
	return a.WriteHeaderUse(s, s.Gen(), status, headers)
}

// hasUpperASCII reports whether s has an upper-case ASCII letter ('A' to 'Z'). It
// reads the name a word at a time (celeris#1777): a name of 8 bytes or more as 8-byte
// words, the last one overlapping the one before it; of 4 to 7 bytes as two
// overlapping 4-byte words; shorter ones byte by byte. The loads are the
// little-endian byte pattern the compiler merges into one load. Exact for every byte
// value (see the table test): see upperWord64.
func hasUpperASCII(s string) bool {
	n := len(s)
	if n >= 8 {
		i := 0
		for ; i+8 <= n; i += 8 {
			if upperWord64(load64LE(s, i)) {
				return true
			}
		}
		if i < n {
			return upperWord64(load64LE(s, n-8))
		}
		return false
	}
	if n >= 4 {
		return upperWord32(load32LE(s, 0)) || upperWord32(load32LE(s, n-4))
	}
	for i := 0; i < n; i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			return true
		}
	}
	return false
}

// load64LE and load32LE slice first, so that the compiler knows the length of what
// it indexes and drops the per-byte bounds checks.
func load64LE(s string, i int) uint64 {
	b := s[i : i+8]
	return uint64(b[0]) | uint64(b[1])<<8 | uint64(b[2])<<16 | uint64(b[3])<<24 |
		uint64(b[4])<<32 | uint64(b[5])<<40 | uint64(b[6])<<48 | uint64(b[7])<<56
}

func load32LE(s string, i int) uint32 {
	b := s[i : i+4]
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}

// upperWord64 reports whether any byte of w is in 'A'..'Z' (0x41..0x5A). Each lane:
// a = b&0x7f (so the additions below never carry into the next lane); a+0x3f has its
// high bit set iff a >= 0x41; a+0x25 iff a >= 0x5b; a byte is upper-case iff the
// first is set, the second is not, and b itself had no high bit (a non-ASCII byte is
// not upper-case).
func upperWord64(w uint64) bool {
	const ones = 0x0101010101010101
	a := w & (0x7f * ones)
	return (a+0x3f*ones)&^(a+0x25*ones)&^w&(0x80*ones) != 0
}

func upperWord32(w uint32) bool {
	const ones = 0x01010101
	a := w & (0x7f * ones)
	return (a+0x3f*ones)&^(a+0x25*ones)&^w&(0x80*ones) != 0
}

// WriteHeaderUse is WriteHeader for a StreamWriter: it is refused, queueing
// nothing and marking nothing on the stream, once gen is no longer the
// stream's use (celeris#904).
func (a *h2ResponseAdapter) WriteHeaderUse(s *stream.Stream, gen uint64, status int, headers [][2]string) error {
	status = wireStatus(status)
	if err := s.UseLock(gen); err != nil {
		return err
	}
	defer s.UseUnlock()
	// A final head was already sent (a 1xx may still be followed by the final
	// head; nothing may follow it): a second HEADERS would be read as trailers
	// without END_STREAM. std sends nothing and returns nil, so do we
	// (celeris#1770).
	if s.FinalHeadSent() {
		return nil
	}
	enc := getH2StreamEncoder()

	var hdrBuf [16][2]string
	responseHeaders := hdrBuf[:0:16]
	if len(headers)+1 > 16 {
		responseHeaders = make([][2]string, 0, len(headers)+1)
	}
	responseHeaders = append(responseHeaders, [2]string{":status", statusCodeString(status)})
	// Field names on HTTP/2 are lowercase (RFC 9113 section 8.2.1): a StreamWriter's
	// caller gives them as it likes, so a name with an upper-case byte is lowercased
	// (celeris#1777). The scan costs a few instructions per name byte, once per stream,
	// and allocates nothing for a name that is already lowercase.
	lower := false
	for i := range headers {
		if hasUpperASCII(headers[i][0]) {
			lower = true
			break
		}
	}
	noLength := status < 200 || status == 204
	if noLength || lower {
		// A 1xx or 204 head never carries a content-length (RFC 9110 section 8.6);
		// a 304 may keep one (celeris#1770).
		for _, h := range headers {
			if noLength && len(h[0]) == len("content-length") && strings.EqualFold(h[0], "content-length") {
				continue
			}
			if lower && hasUpperASCII(h[0]) {
				h[0] = strings.ToLower(h[0])
			}
			responseHeaders = append(responseHeaders, h)
		}
	} else {
		responseHeaders = append(responseHeaders, headers...)
	}

	headerBlock, err := enc.encodeHeaders(responseHeaders)
	if err != nil {
		putH2StreamEncoder(enc)
		return fmt.Errorf("HPACK encode error: %w", err)
	}
	if status >= 200 { // no date on an interim head
		headerBlock = enc.withDate()
	}

	maxFrame := a.peerMaxFrame()

	pooled := getH2FrameBuf()
	frameBuf := (*pooled)[:0]
	needed := 9 + len(headerBlock)
	if cap(frameBuf) < needed {
		frameBuf = make([]byte, 0, needed)
	}
	frameBuf = appendH2Headers(frameBuf, s.ID, false, headerBlock, maxFrame)

	putH2StreamEncoder(enc)

	*pooled = frameBuf
	a.writeQueue.Enqueue(s.ID, pooled)
	// A streamed response is whole only once it is closed: the processor
	// settles one whose handler returned without closing it, held to the
	// content-length these headers declare (celeris#889). Marked before
	// headersSent, so a stream with HEADERS out is never taken for a response
	// written whole.
	s.NoteStreamHeader(status, headers)
	s.SetHeadersSent()
	return nil
}

// Write sends a chunk of a streamed response body (celeris#904). It honours
// both of the peer's flow-control windows (RFC 9113 §6.9.1), reserving what it
// sends from each, as WriteResponse does:
//
//   - On a pool goroutine (an async route; a sync one the budget put on the pool), it sends what
//     the windows allow and waits for the rest (Stream.AwaitSendWindow), the
//     way net/http's server blocks a handler's Write on flow control. The wait
//     takes the same WriteTimeout deadline #906 gives WriteResponse's
//     (sendRest), counted from the moment this call first has to wait, so a peer that withholds window cannot
//     hold the goroutine, or a sync handler waiting on a lock it holds, for
//     good: then the stream is reset with INTERNAL_ERROR and Write returns an
//     error wrapping os.ErrDeadlineExceeded. One deadline per Write, not per
//     response: a stream (SSE) is meant to outlast any one write. If the
//     stream ends while Write waits (the peer reset it, the connection
//     closed), Write returns the stream's context error.
//   - Otherwise (a sync handler streaming inline on the event loop, or a goroutine
//     it detached: neither is flagged as a pool handler) it cannot wait: what
//     the windows refuse is buffered on the stream behind the DATA already
//     sent, charged to the connection's outbound budget (which the budget does
//     not limit here: a slow inline stream can push its connection over budget,
//     and its later sync GETs then run on the pool), and the loop sends it as
//     the peer grants window. Write returns at once.
//
// A StreamWriter that outlives its handler is refused (WriteUse): on HTTP/2 the
// stream ends when the handler returns, so a goroutine it started that writes
// later gets stream.ErrStreamEnded, and nothing is sent or buffered.
//
// Without a manager (adapters built by unit tests) there is no flow control.
func (a *h2ResponseAdapter) Write(s *stream.Stream, data []byte) error {
	return a.WriteUse(s, s.Gen(), data)
}

// WriteUse is Write for a StreamWriter (UseStreamer): gen is the use token it
// took when it was made. Once the stream's use is over (its handler returned,
// it was released, the peer reset it) the call is refused with an error and
// sends, buffers and charges nothing (celeris#904); every step that touches
// the stream is checked against gen under the lock its release takes.
func (a *h2ResponseAdapter) WriteUse(s *stream.Stream, gen uint64, data []byte) error {
	m := a.manager
	if m == nil {
		// RFC 9110 §9.3.2 / RFC 9113 §8.1.1: no DATA payload on a HEAD
		// response. Close still ends the stream with an empty DATA frame.
		if s.IsHEAD || len(data) == 0 {
			return nil
		}
		a.sendData(s.ID, false, data)
		return nil
	}
	total := len(data)
	n, id, onPool, err := m.StreamWrite(s, gen, data, a.sendData)
	if err != nil {
		return err
	}
	data = data[n:]
	if !onPool {
		return nil // taken whole: sent, buffered behind the DATA already sent, or a HEAD's, dropped
	}
	// A pool goroutine: wait for the windows and send as they allow. The wait
	// is judged as a minimum rate of WriteTimeout (stream.AwaitSendWindowRateUse),
	// from the moment the call first has to wait: a Write that finds the windows
	// open reads no clock, and takes one lock. One wait per Write, not per
	// response: a stream (SSE) is meant to outlast any one write.
	w := stream.SendWait{Loops: a.loops}
	defer w.End(s, gen)
	for len(data) > 0 {
		if err := s.AwaitSendWindowRateUse(gen, &w, len(data)); err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				if err == stream.ErrAbortStall {
					return a.abortStalled(s, gen) // closed by its owner, and the peer stopped granting
				}
				return err // reset by the peer, the connection closed, or the stream's use is over
			}
			a.resetStreamUse(s, gen, http2.ErrCodeInternal)
			a.logWaitReset(id, len(data), &w)
			return waitRateError(id, len(data), fmt.Sprintf("a write of %d bytes", total), a.writeTimeout, &w, err)
		}
		n, _, _, err := m.StreamWrite(s, gen, data, a.sendData)
		if err != nil {
			return err
		}
		data = data[n:]
	}
	return nil
}

// UnsentUse implements stream.DrainStreamer: the DATA the stream holds
// buffered for the peer's windows. A handler on the worker pool has none (its
// Write waits for the windows); an inline one has what the windows refused.
func (a *h2ResponseAdapter) UnsentUse(s *stream.Stream, gen uint64) int {
	n, _, _ := s.OutboundStateUse(gen)
	return n
}

// WaitDrainUse implements stream.DrainStreamer. On the worker pool a Write
// already waited for the peer's windows, so there is nothing to wait for and it
// returns nil at once. A handler that is not on the pool (a route not marked
// Async, run inline on the event loop, or a goroutine it started) cannot wait:
// ErrWaitOnLoop at once, with what the windows refused buffered on the stream.
// A stream whose use is over returns stream.ErrStreamEnded.
func (a *h2ResponseAdapter) WaitDrainUse(_ context.Context, s *stream.Stream, gen uint64, _ int) error {
	_, onPool, err := s.OutboundStateUse(gen)
	if err != nil {
		return err
	}
	if !onPool {
		return ErrWaitOnLoop
	}
	return nil
}

func (a *h2ResponseAdapter) Flush(_ *stream.Stream) error {
	return nil // write queue data is drained by event loop
}

// Close ends a streamed response: an empty DATA frame with END_STREAM,
// queued at once, or, when the stream still has DATA buffered for the peer's
// window (an inline handler's), carried by the last of it (EndOutbound).
func (a *h2ResponseAdapter) Close(s *stream.Stream) error {
	return a.CloseUse(s, s.Gen())
}

// CloseUse is Close for a StreamWriter: refused, sending nothing, once gen is
// no longer the stream's use, and on a stream that was reset (the peer's
// RST_STREAM, or the server's at a Write's timeout): RFC 9113 §5.1 allows no
// frame after one.
func (a *h2ResponseAdapter) CloseUse(s *stream.Stream, gen uint64) error {
	if m := a.manager; m != nil {
		return m.EndOutbound(s, gen, a.sendData)
	}
	if !s.Streamed() { // no HEADERS yet, or a whole response: nothing to end (celeris#1766)
		s.NoteClosedUnsent()
		return nil
	}
	a.sendData(s.ID, true, nil)
	return nil
}

// sendData frames data as DATA for stream id, fragmented by the peer's
// SETTINGS_MAX_FRAME_SIZE (RFC 9113 §4.2), and queues it behind the stream's
// earlier frames (all of a stream's frames go to one shard). endStream is
// set on the last frame; data may be empty only with endStream. The bytes are
// copied into the frame buffer, so data may be a view of the caller's buffer.
// Safe on any goroutine; it wakes the event loop.
func (a *h2ResponseAdapter) sendData(id uint32, endStream bool, data []byte) {
	a.writeQueue.Enqueue(id, a.dataFrames(id, endStream, data))
}

// sendDataFromLoop is sendData for the event loop's own flushes inside
// ProcessH2 (Processor.SetOutboundSink): it needs no wakeup.
func (a *h2ResponseAdapter) sendDataFromLoop(id uint32, endStream bool, data []byte) {
	a.writeQueue.enqueueFromLoop(id, a.dataFrames(id, endStream, data))
}

func (a *h2ResponseAdapter) dataFrames(id uint32, endStream bool, data []byte) *[]byte {
	maxFrame := a.peerMaxFrame()
	pooled := getH2FrameBuf()
	frameBuf := (*pooled)[:0]
	// Worst case: one 9-byte header per maxFrame-sized chunk plus the data itself.
	if need := h2DataFramesLen(len(data), maxFrame); cap(frameBuf) < need {
		frameBuf = make([]byte, 0, need)
	}
	frameBuf = appendH2DataFragmented(frameBuf, id, endStream, data, maxFrame)
	*pooled = frameBuf
	return pooled
}

var _ stream.Streamer = (*h1ResponseAdapter)(nil)
var _ stream.DrainStreamer = (*h1ResponseAdapter)(nil)
var _ stream.FailureAnswerer = (*h1ResponseAdapter)(nil)
var _ stream.DoneCompleter = (*h1ResponseAdapter)(nil)
var _ stream.Streamer = (*h2ResponseAdapter)(nil)
var _ stream.DrainStreamer = (*h2ResponseAdapter)(nil)
var _ stream.DrainStreamer = (*h2InlineResponseAdapter)(nil)
var _ stream.UseStreamer = (*h2ResponseAdapter)(nil)

func writeErrorResponse(write func([]byte), status int, message string) {
	pooled := getResponseBuffer()
	buf := (*pooled)[:0]
	buf = appendStatusLine(buf, status)
	buf = append(buf, "content-type: text/plain; charset=utf-8\r\n"...)
	buf = append(buf, "content-length: "...)
	buf = strconv.AppendInt(buf, int64(len(message)), 10)
	buf = append(buf, crlf...)
	buf = append(buf, "connection: close\r\n"...)
	buf = append(buf, crlf...)
	buf = append(buf, message...)
	write(buf)
	*pooled = buf
	putResponseBuffer(pooled)
}
