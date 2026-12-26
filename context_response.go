package celeris

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/internal/httprange"
	"github.com/goceleris/celeris/internal/mono"
	"github.com/goceleris/celeris/internal/negotiate"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/rootfs"
)

var smallInts [1000]string

func init() {
	for i := range smallInts {
		smallInts[i] = strconv.Itoa(i)
	}
}

func itoa(n int) string {
	if uint(n) < uint(len(smallInts)) {
		return smallInts[n]
	}
	return strconv.Itoa(n)
}

type jsonState struct {
	buf bytes.Buffer
	enc *json.Encoder
}

var jsonEncPool = sync.Pool{New: func() any {
	s := &jsonState{}
	s.enc = json.NewEncoder(&s.buf)
	s.enc.SetEscapeHTML(false)
	return s
}}

// Status sets the response status code and returns the Context for chaining.
// Note: response methods (JSON, Blob, etc.) take their own status code
// parameter and do not read the value set by Status.
func (c *Context) Status(code int) *Context {
	if keptContextCheck {
		c.panicIfKept("Status")
	}
	c.statusCode = code
	return c
}

// StatusJSON serializes v as JSON using the status code set by [Status].
// Equivalent to c.JSON(c.statusCode, v).
func (c *Context) StatusJSON(v any) error {
	if keptContextCheck {
		c.panicIfKept("StatusJSON")
	}
	return c.JSON(c.statusCode, v)
}

// StatusXML serializes v as XML using the status code set by [Status].
// Equivalent to c.XML(c.statusCode, v).
func (c *Context) StatusXML(v any) error {
	if keptContextCheck {
		c.panicIfKept("StatusXML")
	}
	return c.XML(c.statusCode, v)
}

// StatusString writes a plain-text response using the status code set by [Status].
// Equivalent to c.Blob(c.statusCode, "text/plain", []byte(s)).
func (c *Context) StatusString(s string) error {
	if keptContextCheck {
		c.panicIfKept("StatusString")
	}
	return c.Blob(c.statusCode, "text/plain", unsafe.Slice(unsafe.StringData(s), len(s)))
}

// StatusBlob writes a response using the status code set by [Status].
// Equivalent to c.Blob(c.statusCode, contentType, data).
func (c *Context) StatusBlob(contentType string, data []byte) error {
	if keptContextCheck {
		c.panicIfKept("StatusBlob")
	}
	return c.Blob(c.statusCode, contentType, data)
}

// jsonFastBufPool backs the reflection-free fast path in [Context.JSON]
// for common API response shapes (map[string]string with ASCII-safe
// values). c.Blob either copies the payload into capturedBody
// (buffered mode) or writes it synchronously to the stream, so the
// buffer is always safe to recycle once Blob returns.
var jsonFastBufPool = sync.Pool{New: func() any { b := make([]byte, 0, 256); return &b }}

// JSON serializes v as JSON and writes it with the given status code.
// Returns ErrResponseWritten if a response has already been sent.
func (c *Context) JSON(code int, v any) error {
	if keptContextCheck {
		c.panicIfKept("JSON")
	}
	// Fast path: primitive/map/slice shapes the reflection-free
	// encoder can emit byte-identically to stdlib encoding/json.
	// Nested maps and slices are supported recursively — covers the
	// bulk of JSON-over-HTTP traffic (status envelopes, list endpoints,
	// {"data": [...]} shapes). See jsonSafeValue for the whitelist.
	if jsonSafeValue(v) {
		bp := jsonFastBufPool.Get().(*[]byte)
		buf := appendJSONValue((*bp)[:0], v)
		err := c.Blob(code, "application/json", buf)
		*bp = buf
		jsonFastBufPool.Put(bp)
		return err
	}
	js := jsonEncPool.Get().(*jsonState)
	js.buf.Reset()
	if err := js.enc.Encode(v); err != nil {
		jsonEncPool.Put(js)
		return err
	}
	b := js.buf.Bytes()
	if len(b) > 0 && b[len(b)-1] == '\n' {
		b = b[:len(b)-1]
	}
	err := c.Blob(code, "application/json", b)
	jsonEncPool.Put(js)
	return err
}

// jsonFastMaxKeys caps the number of entries the map fast paths
// handle. Keeps the key-sort stack buffer finite; larger maps fall
// back to encoding/json. Captures the 99th percentile of status /
// error / info response shapes.
const jsonFastMaxKeys = 16

// jsonSafeValue reports whether v and all nested values are shapes
// and primitives the reflection-free encoder can emit byte-identically
// to stdlib encoding/json. Floats, non-ASCII strings, maps with >16
// keys, and anything outside the explicit whitelist fall through to
// encoding/json — the fast path never emits a divergent byte.
func jsonSafeValue(v any) bool {
	switch x := v.(type) {
	case nil:
		return true
	case bool:
		return true
	case string:
		return jsonClassifyString(x) != jsonStringBail
	case int, int8, int16, int32, int64,
		uint8, uint16, uint32, uint, uint64, uintptr:
		return true
	case float32:
		f := float64(x)
		return !math.IsNaN(f) && !math.IsInf(f, 0)
	case float64:
		return !math.IsNaN(x) && !math.IsInf(x, 0)
	case map[string]string:
		if len(x) > jsonFastMaxKeys {
			return false
		}
		for k, v := range x {
			// Keys must be verbatim-safe (we don't escape keys); values
			// can use the escape emitter.
			if !jsonIsSafeASCII(k) || jsonClassifyString(v) == jsonStringBail {
				return false
			}
		}
		return true
	case map[string]any:
		if len(x) > jsonFastMaxKeys {
			return false
		}
		for k, v := range x {
			if !jsonIsSafeASCII(k) || !jsonSafeValue(v) {
				return false
			}
		}
		return true
	case []string:
		for i := range x {
			if jsonClassifyString(x[i]) == jsonStringBail {
				return false
			}
		}
		return true
	case []any:
		for i := range x {
			if !jsonSafeValue(x[i]) {
				return false
			}
		}
		return true
	case []int, []int64, []bool, []uint64:
		// Element types that emit byte-identically via strconv.Append*
		// / "true"/"false". No per-element safety check needed.
		return true
	default:
		_ = x
		return false
	}
}

// appendJSONValue emits v's JSON encoding into dst. Caller must have
// verified v via jsonSafeValue — any other input results in undefined
// output. Output is byte-identical to what encoding/json with
// SetEscapeHTML(false) would produce.
func appendJSONValue(dst []byte, v any) []byte {
	switch x := v.(type) {
	case nil:
		return append(dst, "null"...)
	case bool:
		if x {
			return append(dst, "true"...)
		}
		return append(dst, "false"...)
	case string:
		return appendJSONString(dst, x)
	case int:
		return strconv.AppendInt(dst, int64(x), 10)
	case int8:
		return strconv.AppendInt(dst, int64(x), 10)
	case int16:
		return strconv.AppendInt(dst, int64(x), 10)
	case int32:
		return strconv.AppendInt(dst, int64(x), 10)
	case int64:
		return strconv.AppendInt(dst, x, 10)
	case uint8:
		return strconv.AppendUint(dst, uint64(x), 10)
	case uint16:
		return strconv.AppendUint(dst, uint64(x), 10)
	case uint32:
		return strconv.AppendUint(dst, uint64(x), 10)
	case uint:
		return strconv.AppendUint(dst, uint64(x), 10)
	case uint64:
		return strconv.AppendUint(dst, x, 10)
	case uintptr:
		return strconv.AppendUint(dst, uint64(x), 10)
	case float32:
		return appendJSONFloat(dst, float64(x))
	case float64:
		return appendJSONFloat(dst, x)
	case map[string]string:
		var keyBuf [jsonFastMaxKeys]string
		keys := keyBuf[:0]
		for k := range x {
			keys = append(keys, k)
		}
		sortJSONKeys(keys)
		dst = append(dst, '{')
		for i, k := range keys {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = append(dst, '"')
			dst = append(dst, k...)
			dst = append(dst, '"', ':')
			dst = appendJSONString(dst, x[k])
		}
		return append(dst, '}')
	case map[string]any:
		var keyBuf [jsonFastMaxKeys]string
		keys := keyBuf[:0]
		for k := range x {
			keys = append(keys, k)
		}
		sortJSONKeys(keys)
		dst = append(dst, '{')
		for i, k := range keys {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = append(dst, '"')
			dst = append(dst, k...)
			dst = append(dst, '"', ':')
			dst = appendJSONValue(dst, x[k])
		}
		return append(dst, '}')
	case []string:
		if x == nil {
			return append(dst, "null"...)
		}
		dst = append(dst, '[')
		for i, s := range x {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendJSONString(dst, s)
		}
		return append(dst, ']')
	case []any:
		if x == nil {
			return append(dst, "null"...)
		}
		dst = append(dst, '[')
		for i, e := range x {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = appendJSONValue(dst, e)
		}
		return append(dst, ']')
	case []int:
		if x == nil {
			return append(dst, "null"...)
		}
		dst = append(dst, '[')
		for i, n := range x {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = strconv.AppendInt(dst, int64(n), 10)
		}
		return append(dst, ']')
	case []int64:
		if x == nil {
			return append(dst, "null"...)
		}
		dst = append(dst, '[')
		for i, n := range x {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = strconv.AppendInt(dst, n, 10)
		}
		return append(dst, ']')
	case []uint64:
		if x == nil {
			return append(dst, "null"...)
		}
		dst = append(dst, '[')
		for i, n := range x {
			if i > 0 {
				dst = append(dst, ',')
			}
			dst = strconv.AppendUint(dst, n, 10)
		}
		return append(dst, ']')
	case []bool:
		if x == nil {
			return append(dst, "null"...)
		}
		dst = append(dst, '[')
		for i, b := range x {
			if i > 0 {
				dst = append(dst, ',')
			}
			if b {
				dst = append(dst, "true"...)
			} else {
				dst = append(dst, "false"...)
			}
		}
		return append(dst, ']')
	}
	return dst
}

// sortJSONKeys is an in-place insertion sort for the small key slices
// the JSON fast paths produce (≤ jsonFastMaxKeys = 16 entries). Avoids
// the interface-conversion heap alloc that sort.Strings would require
// and is competitive with quicksort at these sizes.
func sortJSONKeys(keys []string) {
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j-1] > keys[j]; j-- {
			keys[j-1], keys[j] = keys[j], keys[j-1]
		}
	}
}

// appendJSONFloat emits f using stdlib encoding/json's format rules:
// 'f' notation inside [1e-6, 1e21) and 'e' outside. The exponent
// gets stdlib's "e-09 → e-9" cleanup pass. Caller must have
// excluded NaN/Inf via jsonSafeValue.
func appendJSONFloat(dst []byte, f float64) []byte {
	abs := math.Abs(f)
	format := byte('f')
	if abs != 0 && (abs < 1e-6 || abs >= 1e21) {
		format = 'e'
	}
	start := len(dst)
	dst = strconv.AppendFloat(dst, f, format, -1, 64)
	if format == 'e' {
		n := len(dst)
		if n-start >= 4 && dst[n-4] == 'e' && dst[n-3] == '-' && dst[n-2] == '0' {
			dst[n-2] = dst[n-1]
			dst = dst[:n-1]
		}
	}
	return dst
}

// appendJSONString writes s as a JSON-quoted string with stdlib-
// compatible escaping for ", \, control characters, and the
// U+2028/U+2029 separators. Callers must have classified s as
// non-bail via jsonClassifyString — invalid UTF-8 inputs produce
// divergent output vs stdlib here.
//
// Runs of unescaped bytes are appended as a single span, so the
// common case (no escapes at all) costs a single append plus the
// two quote bytes.
func appendJSONString(dst []byte, s string) []byte {
	dst = append(dst, '"')
	start := 0
	for i := 0; i < len(s); {
		b := s[i]
		// ASCII escape-needing bytes: < 0x20, " (0x22), \ (0x5C).
		// 0x7F (DEL) is NOT escaped by stdlib under SetEscapeHTML(false),
		// so we pass it through verbatim.
		if b < 0x80 {
			if b < 0x20 || b == '"' || b == '\\' {
				dst = append(dst, s[start:i]...)
				dst = appendJSONEscapeByte(dst, b)
				i++
				start = i
				continue
			}
			i++
			continue
		}
		// U+2028 (E2 80 A8) / U+2029 (E2 80 A9) — stdlib escapes even
		// with HTML off. Detect without full UTF-8 decode.
		if b == 0xE2 && i+2 < len(s) && s[i+1] == 0x80 && (s[i+2] == 0xA8 || s[i+2] == 0xA9) {
			dst = append(dst, s[start:i]...)
			dst = append(dst, '\\', 'u', '2', '0', '2')
			if s[i+2] == 0xA8 {
				dst = append(dst, '8')
			} else {
				dst = append(dst, '9')
			}
			i += 3
			start = i
			continue
		}
		// Any other 0x80+ byte is a valid UTF-8 continuation/lead
		// (classified non-bail by caller); emit verbatim.
		i++
	}
	dst = append(dst, s[start:]...)
	return append(dst, '"')
}

// appendJSONEscapeByte writes the stdlib-compatible escape for a
// single byte known to require escaping (< 0x20, ", or \).
func appendJSONEscapeByte(dst []byte, b byte) []byte {
	switch b {
	case '"':
		return append(dst, '\\', '"')
	case '\\':
		return append(dst, '\\', '\\')
	case '\n':
		return append(dst, '\\', 'n')
	case '\r':
		return append(dst, '\\', 'r')
	case '\t':
		return append(dst, '\\', 't')
	case '\b':
		return append(dst, '\\', 'b')
	case '\f':
		return append(dst, '\\', 'f')
	}
	const hex = "0123456789abcdef"
	return append(dst, '\\', 'u', '0', '0', hex[b>>4], hex[b&0xF])
}

// jsonStringClass classifies how s can participate in the fast path.
const (
	jsonStringVerbatim = iota // emit as-is between quotes, no escaping
	jsonStringEscape          // needs byte-level escaping but still fast
	jsonStringBail            // invalid UTF-8; fall back to encoding/json
)

// jsonClassifyString returns jsonStringVerbatim when s is printable
// ASCII + valid UTF-8 with no escape-triggering bytes, jsonStringEscape
// when s is valid UTF-8 but contains " / \ / control chars /
// U+2028 / U+2029 (which appendJSONEscapedString handles), and
// jsonStringBail when s contains invalid UTF-8 (stdlib emits \ufffd
// for each invalid byte — cheaper to fall back than to replicate).
func jsonClassifyString(s string) int {
	kind := jsonStringVerbatim
	for i := 0; i < len(s); {
		b := s[i]
		if b < 0x20 || b == '"' || b == '\\' {
			kind = jsonStringEscape
			i++
			continue
		}
		if b < 0x80 {
			// Printable ASCII and 0x7F: both pass through without
			// escaping under SetEscapeHTML(false).
			i++
			continue
		}
		// Multi-byte UTF-8: validate and check for U+2028 / U+2029
		// (the only non-ASCII runes stdlib still escapes with HTML
		// off). Invalid UTF-8 bails — stdlib emits \ufffd for each
		// invalid byte and that format is awkward to replicate.
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 {
			return jsonStringBail
		}
		if r == 0x2028 || r == 0x2029 {
			kind = jsonStringEscape
		}
		i += size
	}
	return kind
}

// jsonIsSafeASCII (legacy shim) returns true iff s is verbatim-safe.
// The broader classification is jsonClassifyString; existing callers
// (map/slice key scans) only care about the boolean answer.
func jsonIsSafeASCII(s string) bool {
	return jsonClassifyString(s) == jsonStringVerbatim
}

// XML serializes v as XML and writes it with the given status code.
// Returns ErrResponseWritten if a response has already been sent.
func (c *Context) XML(code int, v any) error {
	if keptContextCheck {
		c.panicIfKept("XML")
	}
	data, err := xml.Marshal(v)
	if err != nil {
		return err
	}
	return c.Blob(code, "application/xml", data)
}

// HTML writes an HTML response with the given status code.
// Returns ErrResponseWritten if a response has already been sent.
func (c *Context) HTML(code int, html string) error {
	if keptContextCheck {
		c.panicIfKept("HTML")
	}
	return c.Blob(code, "text/html; charset=utf-8", unsafe.Slice(unsafe.StringData(html), len(html)))
}

// String writes a formatted string response.
// Returns ErrResponseWritten if a response has already been sent.
func (c *Context) String(code int, format string, args ...any) error {
	if keptContextCheck {
		c.panicIfKept("String")
	}
	var body string
	if len(args) > 0 {
		body = fmt.Sprintf(format, args...)
	} else {
		body = format
	}
	return c.Blob(code, "text/plain", unsafe.Slice(unsafe.StringData(body), len(body)))
}

// Blob writes a response with the given content type and data.
// Returns ErrResponseWritten if a response has already been sent.
// Returns ErrDetached if the Context has been detached (e.g. by a
// WebSocket or SSE middleware) — use the middleware's own write API.
func (c *Context) Blob(code int, contentType string, data []byte) error {
	if keptContextCheck {
		c.panicIfKept("Blob")
	}
	if c.written {
		return ErrResponseWritten
	}
	if c.detached {
		return c.refuseDetached()
	}
	if c.bufferDepth > 0 {
		c.capturedBody = append(c.capturedBody[:0], data...)
		c.capturedStatus = code
		c.capturedType = contentType
		c.statusCode = code
		c.buffered = true
		return nil
	}
	if c.beforeSend.Load() != nil {
		if err := c.runBeforeSend(); err != nil {
			return err
		}
	}
	c.statusCode = code
	c.written = true
	c.bytesWritten = len(data)
	if c.captureBody {
		c.capturedBody = make([]byte, len(data))
		copy(c.capturedBody, data)
		c.capturedStatus = code
		c.capturedType = contentType
	}
	// Skip the stripCRLF function call when the contentType is already
	// clean (the dominant case — handlers pass string literals like
	// "application/json"). Inline the ContainsAny check so the common
	// path is one branch + zero allocations.
	ct := contentType
	for i := 0; i < len(contentType); i++ {
		b := contentType[i]
		if b == '\r' || b == '\n' || b == 0 {
			ct = stripCRLF(contentType)
			break
		}
	}
	nUser := len(c.respHeaders)
	total := nUser + 2
	var headers [][2]string
	if total <= len(c.respHdrBuf) {
		// respHeaders shares backing array with respHdrBuf — copy user
		// headers to a stack temporary before overwriting the buffer.
		// Sized respHdrBufCap - 2: the max user headers reachable on this
		// path once content-type + content-length take two slots. Derived
		// from the same const as respHdrBuf so the two cannot drift.
		var tmp [respHdrBufCap - 2][2]string
		copy(tmp[:nUser], c.respHeaders)
		headers = c.respHdrBuf[:0:len(c.respHdrBuf)]
		headers = append(headers, [2]string{"content-type", ct})
		headers = append(headers, [2]string{"content-length", itoa(len(data))})
		headers = append(headers, tmp[:nUser]...)
	} else {
		// Reuse a per-Context scratch instead of allocating per request — the
		// dominant header-heavy Blob alloc (total > respHdrBuf) lived here.
		// respHeaders never aliases blobHdrScratch (separate buffers; the
		// append below copies the [2]string values).
		if cap(c.blobHdrScratch) < total {
			c.blobHdrScratch = make([][2]string, 0, total)
		}
		headers = c.blobHdrScratch[:0]
		headers = append(headers, [2]string{"content-type", ct})
		headers = append(headers, [2]string{"content-length", itoa(len(data))})
		headers = append(headers, c.respHeaders...)
	}
	if c.stream.ResponseWriter != nil {
		return c.stream.ResponseWriter.WriteResponse(c.stream, code, headers, data)
	}
	return nil
}

// NoContent writes a response with no body.
// Returns ErrResponseWritten if a response has already been sent.
// Returns ErrDetached if the Context has been detached, as [Context.Blob]
// does: a detached request is answered by whoever took it over, and on
// HTTP/2 the stream a late call would write to may by then be another
// request's.
func (c *Context) NoContent(code int) error {
	if keptContextCheck {
		c.panicIfKept("NoContent")
	}
	if c.written {
		return ErrResponseWritten
	}
	if c.detached {
		return c.refuseDetached()
	}
	if c.bufferDepth > 0 {
		c.capturedStatus = code
		c.capturedBody = nil
		c.capturedType = ""
		c.statusCode = code
		c.buffered = true
		return nil
	}
	if c.beforeSend.Load() != nil {
		if err := c.runBeforeSend(); err != nil {
			return err
		}
	}
	c.statusCode = code
	c.written = true
	c.bytesWritten = 0
	// No body goes out, so a length set on the Context is not this
	// response's (celeris#1811). A HEAD keeps it, as it declares the GET's,
	// and so do 1xx, 204 and 304.
	if len(c.respHeaders) > 0 && code >= 200 && code != 204 && code != 304 {
		c.zeroDeclaredLength()
	}
	if c.stream.ResponseWriter != nil {
		headers := c.respHeaders
		if len(headers) > 1 {
			headers = bodylessHeaders(headers, headRequest(c.stream))
		}
		return c.stream.ResponseWriter.WriteResponse(c.stream, code, headers, nil)
	}
	return nil
}

// bodylessHeaders returns a list the handler built alone, for a response with
// no body, as the writers can take it (celeris#1811): one content-type and one
// content-length at most, and no handler header that the native HTTP/1 writer
// would send as content-type. That writer takes two fields ending in
// content-length for a writer's own content-type and content-length, and
// writes the first value without its name when it is one it knows by heart. It
// drops Connection fields from a closing response before it looks, so wherever
// such a value sits, the length goes first. headers is not written to.
func bodylessHeaders(headers [][2]string, head bool) [][2]string {
	if stream.NamesTwice(headers) {
		headers = stream.OneOfEach(headers, head)
	}
	length, known := -1, false
	for i, h := range headers {
		switch {
		case h[0] == "content-length":
			length = i
		case h[0] != "content-type" && writerKnowsByHeart(h[1]):
			known = true
		}
	}
	if length <= 0 || !known {
		return headers
	}
	out := make([][2]string, 0, len(headers))
	out = append(out, headers[length])
	out = append(out, headers[:length]...)
	return append(out, headers[length+1:]...)
}

// writerKnowsByHeart reports whether v is a content type the native HTTP/1
// writer has a whole field line for (internal/conn, WriteResponse).
func writerKnowsByHeart(v string) bool {
	switch v {
	case "application/json", "text/plain", "text/html; charset=utf-8", "application/xml", "application/octet-stream":
		return true
	}
	return false
}

// zeroDeclaredLength makes a content-length set on c say 0, unless the request
// on the wire is a HEAD. The wire, not c.method: a middleware may have changed
// that one (SetMethod), and the client still asked for a HEAD or did not. The
// native parsers set Stream.IsHEAD; std and ToHandler keep the :method field.
func (c *Context) zeroDeclaredLength() {
	for _, h := range c.respHeaders {
		if h[0] == "content-length" {
			if !c.stream.IsHEAD && !slices.Contains(c.stream.Headers, [2]string{":method", "HEAD"}) {
				c.SetHeader("content-length", "0")
			}
			return
		}
	}
}

// SetHeader sets a response header, replacing any existing value for the key:
// exactly one value is left, in the place of the first one, and the values
// that [Context.AddHeader] added after it are dropped. Use AddHeader for a
// header that is sent more than once (set-cookie).
// Keys are lowercased for HTTP/2 compliance (RFC 7540 §8.1.2).
// CRLF characters are stripped to prevent header injection.
func (c *Context) SetHeader(key, value string) {
	if keptContextCheck {
		c.panicIfKept("SetHeader")
	}
	// Inline fast path: most programmatic header keys are already lowercase
	// and clean. Scan for uppercase/CRLF and skip function call if clean (P8).
	k := key
	for i := range len(key) {
		b := key[i]
		if b >= 'A' && b <= 'Z' || b == '\r' || b == '\n' || b == 0 {
			k = sanitizeHeaderKey(key)
			break
		}
	}
	v := value
	for i := range len(value) {
		b := value[i]
		if b == '\r' || b == '\n' || b == 0 {
			v = stripCRLF(value)
			break
		}
	}
	for i, h := range c.respHeaders {
		if h[0] == k {
			c.respHeaders[i][1] = v
			if c.respMulti {
				c.dropRespHeaders(i+1, k)
			}
			return
		}
	}
	c.respHeaders = append(c.respHeaders, [2]string{k, v})
}

// dropRespHeaders removes every entry of k from respHeaders[from:], in place
// and without allocating. The slots the list shrinks out of are cleared, so
// reset (which clears up to len) leaves no stale header pointing into a
// request buffer. It first scans without writing, so a list that holds no
// duplicate is left untouched.
//
// Not inlined, on purpose: it runs only when respMulti says a duplicate may
// exist, and inlined it would give SetHeader a larger frame on the path of a
// key that is set once.
//
//go:noinline
func (c *Context) dropRespHeaders(from int, k string) {
	hs := c.respHeaders
	// Read-only scan to the first entry to drop.
	j := from
	for j < len(hs) && hs[j][0] != k {
		j++
	}
	if j == len(hs) {
		return
	}
	for r := j + 1; r < len(hs); r++ {
		if hs[r][0] != k {
			hs[j] = hs[r]
			j++
		}
	}
	clear(hs[j:])
	c.respHeaders = hs[:j]
}

// SetHeaderTrust replaces an existing header with the same key (or
// appends a new one if absent) without sanitizing key or value. Like
// [Context.SetHeader] it leaves exactly one value for the key: the first
// match takes the value and any later match is dropped. The
// caller MUST guarantee:
//
//   - key is lowercase ASCII (no characters in [A-Z]) and contains no
//     CR, LF, or NUL bytes
//   - value contains no CR, LF, or NUL bytes
//
// Compared to [Context.SetHeader] this skips the byte-by-byte
// sanitization scan; compared to [Context.AppendRespHeader] it keeps
// the linear dedup walk so callers do not need to assert that a
// matching key cannot already be present.
//
// Use [Context.SetHeader] when any of these invariants might not hold.
// Suitable for middleware that emits a single header per request from
// validated input (e.g. request-id middleware writing a generated UUID
// under a config-validated header name).
func (c *Context) SetHeaderTrust(key, value string) {
	if keptContextCheck {
		c.panicIfKept("SetHeaderTrust")
	}
	h := c.respHeaders
	for i := range h {
		if h[i][0] == key {
			h[i][1] = value
			if !c.respMulti {
				return
			}
			// A duplicate may exist (see Context.respMulti): drop the later
			// entries. Written out here, with no call, so the function stays
			// inlinable into its callers (inline cost under 80).
			w := i + 1
			for _, e := range h[w:] {
				if e[0] != key {
					h[w] = e
					w++
				}
			}
			clear(h[w:])
			c.respHeaders = h[:w]
			return
		}
	}
	c.respHeaders = append(h, [2]string{key, value})
}

// AppendRespHeader appends a response header without sanitization or
// dedup walk. The caller MUST guarantee:
//
//   - key is lowercase ASCII (no characters in [A-Z]) and contains no
//     CR, LF, or NUL bytes
//   - value contains no CR, LF, or NUL bytes
//   - no header with the same key already exists on the response
//
// Intended for middleware that pre-validates static header pairs at
// initialization (e.g. the secure-headers middleware emitting fixed
// X-Frame-Options / X-Content-Type-Options / etc.) so the per-request
// hot path skips the byte-by-byte sanitization scan and the linear
// dedup walk that [Context.SetHeader] performs.
//
// Use [Context.SetHeader] when any of these invariants might not hold
// — it is the safe default.
func (c *Context) AppendRespHeader(key, value string) {
	if keptContextCheck {
		c.panicIfKept("AppendRespHeader")
	}
	c.respMulti = true
	c.respHeaders = append(c.respHeaders, [2]string{key, value})
}

// AddHeader appends a response header value. Unlike SetHeader, it does not
// replace existing values — use this for headers that allow multiple values
// (e.g. set-cookie).
func (c *Context) AddHeader(key, value string) {
	if keptContextCheck {
		c.panicIfKept("AddHeader")
	}
	k := key
	for i := range len(key) {
		b := key[i]
		if b >= 'A' && b <= 'Z' || b == '\r' || b == '\n' || b == 0 {
			k = sanitizeHeaderKey(key)
			break
		}
	}
	v := value
	for i := range len(value) {
		b := value[i]
		if b == '\r' || b == '\n' || b == 0 {
			v = stripCRLF(value)
			break
		}
	}
	c.respMulti = true
	c.respHeaders = append(c.respHeaders, [2]string{k, v})
}

// varyOn adds name to the response's Vary header, unless a Vary line already
// lists it (in any case) or is "*". name is a canonical header name, clean
// of CR, LF and NUL.
func (c *Context) varyOn(name string) {
	for _, h := range c.respHeaders {
		if h[0] == "vary" && varyLists(h[1], name) {
			return
		}
	}
	c.respMulti = true
	c.respHeaders = append(c.respHeaders, [2]string{"vary", name})
}

// varyLists reports whether the Vary value v lists name, or is "*".
func varyLists(v, name string) bool {
	for v != "" {
		tok := v
		if i := strings.IndexByte(v, ','); i >= 0 {
			tok, v = v[:i], v[i+1:]
		} else {
			v = ""
		}
		tok = strings.TrimSpace(tok)
		if tok == "*" || strings.EqualFold(tok, name) {
			return true
		}
	}
	return false
}

// sanitizeHeaderKey lowercases and strips CRLF/null bytes. Fast path avoids
// allocation when the key is already lowercase and clean (common case).
func sanitizeHeaderKey(s string) string {
	for i := range len(s) {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c == '\r' || c == '\n' || c == 0 {
			return stripCRLF(strings.ToLower(s))
		}
	}
	return s
}

var crlfReplacer = strings.NewReplacer("\r", "", "\n", "", "\x00", "")

// stripCRLF removes \r, \n, and \x00 to prevent HTTP response splitting
// (CWE-113) and null-byte header smuggling.
func stripCRLF(s string) string {
	if strings.ContainsAny(s, "\r\n\x00") {
		return crlfReplacer.Replace(s)
	}
	return s
}

// ResponseHeaders returns the response headers that have been set so far.
// The returned slice must not be modified. Use SetHeader or AddHeader to
// change response headers.
func (c *Context) ResponseHeaders() [][2]string {
	if keptContextCheck {
		c.panicIfKept("ResponseHeaders")
	}
	return c.respHeaders
}

// SetResponseHeaders replaces all response headers. Used by caching middleware
// to replay stored responses. The provided headers are copied; the caller
// retains ownership of the slice.
//
// Give the names in lower case: a name with capitals may not be matched with the headers the response methods set.
func (c *Context) SetResponseHeaders(headers [][2]string) {
	if keptContextCheck {
		c.panicIfKept("SetResponseHeaders")
	}
	c.respMulti = true
	if len(headers) <= len(c.respHdrBuf) {
		copy(c.respHdrBuf[:len(headers)], headers)
		c.respHeaders = c.respHdrBuf[:len(headers)]
	} else if cap(c.respHdrScratch) >= len(headers) {
		c.respHeaders = c.respHdrScratch[:len(headers)]
		copy(c.respHeaders, headers)
	} else {
		c.respHeaders = make([][2]string, len(headers))
		copy(c.respHeaders, headers)
		c.respHdrScratch = c.respHeaders
	}
}

// StatusCode returns the response status code set by the handler.
func (c *Context) StatusCode() int {
	if keptContextCheck {
		c.panicIfKept("StatusCode")
	}
	return c.statusCode
}

// DeleteCookie appends a Set-Cookie header that instructs the client to delete
// the named cookie. The path must match the original cookie's path.
func (c *Context) DeleteCookie(name, path string) {
	if keptContextCheck {
		c.panicIfKept("DeleteCookie")
	}
	c.SetCookie(&Cookie{Name: name, Path: path, MaxAge: -1})
}

// Redirect sends an HTTP redirect to the given URL with the specified status code.
// Returns [ErrInvalidRedirectCode] if code is not in the range 300–308.
// Returns [ErrResponseWritten] if a response has already been sent.
func (c *Context) Redirect(code int, url string) error {
	if keptContextCheck {
		c.panicIfKept("Redirect")
	}
	if code < 300 || code > 308 {
		return fmt.Errorf("%w: %d", ErrInvalidRedirectCode, code)
	}
	if c.written || c.detached {
		// NoContent's answer (ErrResponseWritten, ErrDetached), without the
		// header: a detached Context's goroutine must not touch respHeaders.
		return c.NoContent(code)
	}
	// Before the header is set: a refused send leaves no Location behind for
	// the answer that replaces this one.
	if c.beforeSend.Load() != nil && !c.written && !c.detached && c.bufferDepth == 0 {
		if err := c.runBeforeSend(); err != nil {
			return err
		}
	}
	c.SetHeader("location", url)
	return c.NoContent(code)
}

var cookieUnsafeReplacer = strings.NewReplacer(";", "", "\r", "", "\n", "")

// stripCookieUnsafe strips characters that could inject cookie attributes
// (semicolons) or cause header injection (CRLF) from cookie field values.
func stripCookieUnsafe(s string) string {
	if strings.ContainsAny(s, ";\r\n") {
		return cookieUnsafeReplacer.Replace(s)
	}
	return s
}

// SetCookie appends a Set-Cookie header to the response.
// Cookie values are sent as-is without encoding (per RFC 6265).
// Callers are responsible for encoding values if needed.
// Semicolons in Name, Value, Path, and Domain are stripped to prevent
// cookie attribute injection.
func (c *Context) SetCookie(cookie *Cookie) {
	if keptContextCheck {
		c.panicIfKept("SetCookie")
	}
	// Typical Set-Cookie values are <200B (session/csrf tokens with path,
	// max-age, flags). The 256-byte stack buffer holds the common case
	// without heap; oversize cookies grow via append into heap.
	var buf [256]byte
	dst := buf[:0]
	dst = append(dst, stripCookieUnsafe(cookie.Name)...)
	dst = append(dst, '=')
	dst = append(dst, stripCookieUnsafe(cookie.Value)...)
	if cookie.Path != "" {
		dst = append(dst, "; Path="...)
		dst = append(dst, stripCookieUnsafe(cookie.Path)...)
	}
	if cookie.Domain != "" {
		dst = append(dst, "; Domain="...)
		dst = append(dst, stripCookieUnsafe(cookie.Domain)...)
	}
	if !cookie.Expires.IsZero() {
		dst = append(dst, "; Expires="...)
		dst = cookie.Expires.UTC().AppendFormat(dst, http.TimeFormat)
	}
	if cookie.MaxAge > 0 {
		dst = append(dst, "; Max-Age="...)
		// AppendInt avoids strconv.Itoa's intermediate string alloc.
		dst = strconv.AppendInt(dst, int64(cookie.MaxAge), 10)
	} else if cookie.MaxAge < 0 {
		dst = append(dst, "; Max-Age=0"...)
	}
	if cookie.HTTPOnly {
		dst = append(dst, "; HttpOnly"...)
	}
	if cookie.Secure {
		dst = append(dst, "; Secure"...)
	}
	switch cookie.SameSite {
	case SameSiteLaxMode:
		dst = append(dst, "; SameSite=Lax"...)
	case SameSiteStrictMode:
		dst = append(dst, "; SameSite=Strict"...)
	case SameSiteNoneMode:
		dst = append(dst, "; SameSite=None"...)
	}
	c.AddHeader("set-cookie", string(dst))
}

// File serves the named file. The content type is detected from the file
// extension.
//
// A GET with a single byte range gets 206 Partial Content (a last-pos past
// the end, or a suffix longer than the file, is cut to the file). A range
// set that no byte of the file satisfies gets 416 Range Not Satisfiable with
// "Content-Range: bytes */<size>" and no body. An If-Range header is
// honoured against the ETag and Last-Modified response headers already set
// when File is called (File sets neither itself): the range is served only
// while the client's validator matches (strong comparison for an
// entity-tag, so a weak tag never matches; the same instant for a date),
// otherwise the whole file is sent as a 200. HEAD and other methods ignore
// Range, as do an unknown range unit, an invalid range set, and a set with
// more than one satisfiable range (multipart/byteranges is not supported).
// A 416 carries no Content-Encoding even if the handler set one: its body is
// empty, not an encoded stream. See RFC 9110 §14 and §13.1.5.
//
// The file is capped at 100 MB: [HTTPError] with status 413 if it is larger.
// The file is sent with sendfile(2), not read into memory, only on epoll, for
// an HTTP/1.1 response of at least 16 KiB, when the server has no async
// handlers and no middleware buffers or captures the response (see the
// Response memory section of [Config]). Every other response reads the whole
// file into memory, up to the cap: io_uring, std, HTTP/2, an async route, a
// buffered or captured response, and a response that a pipelined one makes the
// engine copy into its write buffer. For large files, consider using
// StreamWriter instead.
//
// Security: filePath is opened directly — callers MUST sanitize user-supplied
// paths (e.g. filepath.Clean + prefix check) to prevent directory traversal.
func (c *Context) File(filePath string) error {
	if keptContextCheck {
		c.panicIfKept("File")
	}
	return c.serveFile(filePath, "", nil)
}

// staticRoot is the root of Server.Static and Group.Static as the route keeps
// it: a root made of ".." segments is resolved against the working directory
// once, when the route is registered (see ctxkit.ResolveClimbingRoot); any
// other root, the empty one included, is kept as given.
func staticRoot(root string) string {
	if root == "" {
		return root
	}
	root = ctxkit.ResolveClimbingRoot(filepath.Clean(root))
	if resolved, ok := ctxkit.FilesystemRoot(root); ok {
		panic(fmt.Sprintf("celeris: Static root %q resolves to the filesystem root %q, which serves every file the process can read: "+
			"name the directory that holds the public files, or serve a filesystem root on purpose with middleware/static and Config.AllowFilesystemRoot", root, resolved))
	}
	return root
}

// errNotRegular is the error for a path that is not a regular file (a device, a
// FIFO, a socket): reading one is unbounded (/dev/zero) or never ends (a FIFO),
// so none is served. It is an HTTPError 404 that wraps ctxkit.ErrNotRegular.
func errNotRegular() error {
	return NewHTTPError(404, "not a regular file").WithError(ctxkit.ErrNotRegular)
}

// notServable reports whether info is a file that is neither a regular file nor
// a directory.
func notServable(info fs.FileInfo) bool {
	return !info.IsDir() && !info.Mode().IsRegular()
}

// serveFile is File. contentType, when not empty, replaces the type taken from
// filePath's extension. onOpen, when not nil, runs once the file is open and
// its size and mtime are read from the open descriptor, before the response is
// decided and only for a file that is going to be sent (not for a 413):
// middleware/static sets its validators from them there, so they describe the
// bytes that are sent even when the path is replaced meanwhile (celeris#846).
func (c *Context) serveFile(filePath, contentType string, onOpen func(modTime time.Time, size int64)) error {
	// Before the open: open(2) of a FIFO waits for a writer.
	if info, err := os.Stat(filePath); err == nil && notServable(info) {
		return errNotRegular()
	}
	f, _, err := openForServe("", filePath, false, nil)
	if err != nil {
		return err
	}
	return c.serveOpened(f, filePath, contentType, onOpen)
}

// errNotFollowed is openForServe's answer when it was asked to let the kernel
// follow a path and the file was not opened that way.
var errNotFollowed = errors.New("celeris: not opened by following")

// openForServe opens a file that is about to be served: without blocking where
// the platform has O_NONBLOCK, so that a FIFO swapped in for a regular file after
// the stat does not wait in open(2) for a writer (the check on the open
// descriptor then refuses it). opened is the path whose extension gives the
// content type.
//
//   - No base: name is the path the caller of File gave.
//   - follow: name is a path below base as it was asked for, and the kernel
//     follows the symlinks in it that stay below base (rootfs.Base.OpenFollow,
//     Linux); errNotFollowed when the file is not opened that way.
//   - Otherwise name is a resolved path below base, opened by a lookup that
//     cannot leave base (rootfs.Open, celeris#888).
//
// A variable so that a test can change what is under a path that was just
// checked.
var openForServe = func(base, name string, follow bool, hidden func(rel string) bool) (f *os.File, opened string, err error) {
	switch {
	case base == "":
		f, err = openNonblock(name)
	case follow:
		b := rootfs.Base{Dir: base}
		defer b.Close()
		f, target, ok := b.OpenFollow(name, hidden)
		if !ok {
			return nil, "", errNotFollowed
		}
		return f, target, nil
	default:
		f, err = rootfs.Open(base, name)
	}
	return f, name, err
}

// serveOpened serves a file that is open, and closes it. It checks the
// descriptor, which is what is read, and not only the stat that came before it,
// and bounds the buffered read. filePath's extension gives the content type.
func (c *Context) serveOpened(f *os.File, filePath, contentType string, onOpen func(modTime time.Time, size int64)) error {
	defer func() { _ = f.Close() }()

	stat, err := f.Stat()
	if err != nil {
		return err
	}
	if notServable(stat) {
		return errNotRegular()
	}
	size := stat.Size()

	if size > int64(maxStreamBodySize) {
		return NewHTTPError(413, "file exceeds 100MB limit")
	}

	if onOpen != nil {
		onOpen(stat.ModTime(), size)
	}

	if contentType == "" {
		contentType = mime.TypeByExtension(filepath.Ext(filePath))
		if contentType == "" {
			contentType = "application/octet-stream"
		}
	}

	// The answer Blob or the sendfile path below would give, given before the
	// request's headers are read: a Context released while a goroutine kept
	// it no longer has them (celeris#1598).
	if c.isWritten() {
		return ErrResponseWritten
	}
	c.SetHeader("accept-ranges", "bytes")

	if rng := c.Header("range"); rng != "" {
		// If-Range is checked against the validators already on the
		// response (an ETag / Last-Modified the handler or middleware/static
		// set before calling File); File itself sets neither.
		start, end, out := httprange.Decide(c.method, rng, c.Header("if-range"),
			c.respHeader("etag"), c.respHeader("last-modified"), size)
		switch out {
		case httprange.Unsatisfiable:
			var crBuf [32]byte
			c.dropContentFields()
			c.SetHeader("content-range", string(httprange.AppendUnsatisfied(crBuf[:0], size)))
			// The empty body of a 416 is not an encoded stream.
			c.delRespHeader("content-encoding")
			return c.NoContent(http.StatusRequestedRangeNotSatisfiable)
		case httprange.Partial:
			length := end - start + 1
			var crBuf [64]byte
			c.SetHeader("content-range", string(httprange.AppendContentRange(crBuf[:0], start, end, size)))
			// Zero-copy sendfile(2) path (epoll). Falls through to the
			// buffered read+seek path when the engine can't / won't take it.
			if handled, err := c.trySendFile(f, 206, contentType, start, length); handled {
				return err
			}
			if _, err := f.Seek(start, io.SeekStart); err != nil {
				return err
			}
			data := make([]byte, length)
			if _, err := io.ReadFull(f, data); err != nil {
				return err
			}
			return c.Blob(206, contentType, data)
		}
	}

	// Zero-copy sendfile(2) path for the full-file (200) response.
	if handled, err := c.trySendFile(f, 200, contentType, 0, size); handled {
		return err
	}

	// The read is bounded by the size the open file reports (which the cap above
	// bounded): a file that grows meanwhile is cut at the size its validators
	// describe, and a pseudo-file of size 0 that has content (/proc/self/pagemap
	// reads 100 MB) is served empty, as the sendfile path serves it.
	data, err := io.ReadAll(io.LimitReader(f, size))
	if err != nil {
		return err
	}
	return c.Blob(200, contentType, data)
}

// trySendFile attempts to serve [offset, offset+length) of f as the
// response body via the engine's zero-copy sendfile(2) path
// (stream.FileResponder, implemented by the epoll H1 response adapter).
//
// It returns handled=false (having emitted nothing) — so the caller MUST
// fall back to the buffered read+write path — when:
//   - the response is already written or detached;
//   - response buffering or body capture is active (the body must pass
//     through userspace to be buffered/captured);
//   - the ResponseWriter does not implement FileResponder (iouring, std,
//     HTTP/2), or it declines (body below the sendfile threshold).
//
// contentType is emitted as the content-type header; any headers already
// set via c.SetHeader (accept-ranges, content-range, etag, last-modified,
// cache-control, …) are carried through. content-length is supplied by
// the responder from length.
func (c *Context) trySendFile(f *os.File, status int, contentType string, offset, length int64) (bool, error) {
	if c.written || c.detached {
		return false, nil
	}
	// Buffering / capture need the body in userspace; decline so the
	// buffered path runs and the bytes are captured/replayable.
	if c.bufferDepth > 0 || c.captureBody {
		return false, nil
	}
	if c.stream == nil {
		return false, nil
	}
	fr, ok := c.stream.ResponseWriter.(stream.FileResponder)
	if !ok {
		return false, nil
	}
	// Build the header slice: content-type first, then the user headers
	// already accumulated on the Context. content-length is injected by
	// the responder. Mirrors c.Blob's header ordering minus content-length.
	if c.beforeSend.Load() != nil {
		if err := c.runBeforeSend(); err != nil {
			return true, err
		}
	}
	headers := make([][2]string, 0, len(c.respHeaders)+1)
	headers = append(headers, [2]string{"content-type", contentType})
	headers = append(headers, c.respHeaders...)

	handled, err := fr.WriteFileResponse(c.stream, status, headers, f, offset, length)
	if !handled {
		return false, nil
	}
	c.statusCode = status
	c.written = true
	if length >= 0 {
		c.bytesWritten = int(length)
	}
	return true, err
}

// FileFromDir safely serves a file from within baseDir. The userPath is
// cleaned and joined with baseDir; if the result escapes baseDir, a 400
// error is returned. Symlinks are resolved and rechecked to prevent a
// symlink under baseDir from escaping the directory boundary, and the file is
// opened by a lookup that cannot leave baseDir, so a symlink put in the path
// while the request runs is not followed out of it. On Linux that lookup is the
// kernel's (openat2, RESOLVE_BENEATH), which follows the symlinks that stay
// inside as it opens. A baseDir of
// "." or "./" is the working directory and one of "/" the filesystem's root
// (before v1.6.0 these two refused every file with a 400): with "/" nothing is
// outside baseDir, so only the file's own existence limits what userPath may
// name. An empty baseDir is refused with a 400, not read as ".". A relative
// baseDir is read against the working directory at each call; one made of ".."
// segments ("..", "../..") means the directory it resolves to, and a userPath
// that climbs out of that directory is refused (before v1.6.0 it was not: a
// baseDir of ".." served any file the process could read). Hidden files
// (names that start with a dot) are served: the caller chooses the path, and
// the dotfile rule of middleware/static, Server.Static and Group.Static does not
// apply here, and neither does the refusal of a base that is the root of a
// filesystem: a baseDir of "/" serves every file the process can read to a
// userPath the caller got from a client, so choose the path with care. A device,
// a FIFO or a socket is not served: it is an HTTPError 404 "not a regular
// file".
func (c *Context) FileFromDir(baseDir, userPath string) error {
	if keptContextCheck {
		c.panicIfKept("FileFromDir")
	}
	return c.fileFromDir(baseDir, userPath, "", nil, nil)
}

// serveStaticFile is what Server.Static and Group.Static serve with: FileFromDir
// for a directory server, which does not serve hidden files and directories
// (names that start with a dot, except the exact ".well-known"; see
// middleware/static, Config.Dotfiles): a path with such a segment, or that
// leads to one through a symlink, is a 404 whether or not the file exists.
// FileFromDir itself, whose caller chooses the path, is unchanged.
func (c *Context) serveStaticFile(root, tail string) error {
	if ctxkit.HiddenPath(tail) {
		return NewHTTPError(404, "Not Found")
	}
	err := c.fileFromDir(root, tail, "", nil, ctxkit.HiddenPath)
	if errors.Is(err, ctxkit.ErrHidden) || errors.Is(err, ctxkit.ErrNotRegular) || errors.Is(err, ctxkit.ErrEscapes) || errors.Is(err, ctxkit.ErrIsDir) ||
		errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		// a path to a hidden file is a 404 whether or not it exists, and so is a
		// file that is not there (the raw lstat error was a 500)
		return NewHTTPError(404, "Not Found")
	}
	return err
}

// fileFromDir is FileFromDir with serveFile's contentType and onOpen.
func (c *Context) fileFromDir(baseDir, userPath, contentType string, onOpen func(modTime time.Time, size int64), hidden func(rel string) bool) error {
	if baseDir == "" {
		// filepath.Clean("") is ".": an unset root (Server.Static("/f",
		// os.Getenv("DIR"))) would serve the working directory. It was refused
		// before "." was accepted, and stays so.
		return NewHTTPError(400, "invalid file path")
	}
	abs := filepath.Clean(filepath.Join(baseDir, filepath.FromSlash(userPath)))
	base := filepath.Clean(baseDir)
	if !ctxkit.PathWithin(base, abs) {
		return NewHTTPError(400, "invalid file path")
	}
	// Linux: the kernel resolves the path as it opens it and cannot leave base,
	// so there is nothing to check by name first. What it does not open that way
	// (an absolute symlink, one that leaves base, a hidden target, no file, no
	// openat2, no /proc) takes the resolving path below, which gives every
	// refusal its answer.
	if rootfs.Follows() {
		if served, err := c.serveFollowed(base, abs, contentType, onOpen, hidden); served {
			return err
		}
	}
	// Resolve symlinks and recheck prefix to prevent symlink escape.
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return err
	}
	resolvedBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return err
	}
	if !ctxkit.ResolvedWithin(resolvedBase, resolved) {
		return NewHTTPError(400, "invalid file path").WithError(ctxkit.ErrEscapes)
	}
	rel, ok := ctxkit.RelWithin(resolvedBase, resolved)
	if !ok {
		return NewHTTPError(400, "invalid file path").WithError(ctxkit.ErrEscapes)
	}
	// Where the path leads, not only what it says: a visible name that is a
	// symlink to a dotfile of the tree is refused like the dotfile.
	if hidden != nil && hidden(rel) {
		return ctxkit.ErrHidden
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return NewHTTPError(400, "invalid file path").WithError(ctxkit.ErrIsDir)
	}
	if !info.Mode().IsRegular() {
		return errNotRegular()
	}
	// The checks above are by name, and the tree can change after them. The
	// open is the one that holds: it looks the resolved name up below
	// resolvedBase and cannot leave it. rel is empty when baseDir names the file
	// itself.
	openBase, name := resolvedBase, rel
	if rel == "" {
		openBase, name = rootfs.Split(resolved)
	}
	f, _, err := openForServe(openBase, name, false, nil)
	if errors.Is(err, rootfs.ErrChanged) {
		return NewHTTPError(400, "invalid file path").WithError(ctxkit.ErrEscapes)
	}
	if err != nil {
		return err
	}
	return c.serveOpened(f, resolved, contentType, onOpen)
}

// serveFollowed serves abs, a path below base, opened in one pass of the kernel
// that follows the symlinks staying below base and refuses those that leave it.
// served false: the file was not opened this way and nothing was written.
func (c *Context) serveFollowed(base, abs, contentType string, onOpen func(modTime time.Time, size int64), hidden func(rel string) bool) (served bool, err error) {
	name, ok := ctxkit.RelWithin(base, abs)
	if !ok || name == "" {
		return false, nil
	}
	// A stat first, as everywhere: open(2) of a device calls its driver. What
	// it says only chooses the way; the descriptor is what is served.
	if info, err := os.Stat(abs); err != nil || !info.Mode().IsRegular() {
		return false, nil
	}
	f, opened, err := openForServe(base, name, true, hidden)
	if err != nil {
		return false, nil
	}
	return true, c.serveOpened(f, opened, contentType, onOpen)
}

// FileFromFS serves a named file from an [fs.FS] (e.g. embed.FS). The content
// type is detected from the file extension. The file is capped at 100 MB:
// [HTTPError] with status 413 if it is larger. How it is read follows
// [Context.File]: sendfile(2) only where that applies and for a file backed by
// an *os.File (such as os.DirFS), otherwise the whole file is read into memory.
//
// Security: name is passed directly to fsys.Open — callers MUST sanitize
// user-supplied paths to prevent directory traversal. For untrusted input,
// use [Context.FileFromDir] instead.
func (c *Context) FileFromFS(name string, fsys fs.FS) error {
	if keptContextCheck {
		c.panicIfKept("FileFromFS")
	}
	// Before the open: for an os.DirFS, open(2) of a FIFO waits for a writer.
	if bad, _ := ctxkit.NotRegularFS(fsys, name); bad {
		return errNotRegular()
	}
	f, err := fsys.Open(name)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	stat, err := f.Stat()
	if err != nil {
		return err
	}
	if stat.IsDir() {
		return NewHTTPError(400, "path is a directory")
	}
	if !stat.Mode().IsRegular() {
		return errNotRegular()
	}
	size := stat.Size()
	if size > int64(maxStreamBodySize) {
		return NewHTTPError(413, "file exceeds 100MB limit")
	}

	contentType := mime.TypeByExtension(filepath.Ext(name))
	if contentType == "" {
		contentType = "application/octet-stream"
	}

	// Zero-copy sendfile(2) when the fs.FS file is backed by a real
	// *os.File (e.g. os.DirFS). embed.FS and in-memory FSes are not, so
	// this falls through to the buffered read below.
	if osFile, ok := f.(*os.File); ok {
		if handled, err := c.trySendFile(osFile, 200, contentType, 0, size); handled {
			return err
		}
	}

	data, err := io.ReadAll(io.LimitReader(f, size))
	if err != nil {
		return err
	}
	return c.Blob(200, contentType, data)
}

// delRespHeader removes every value of the response header key (lowercase, as
// SetHeader stores it), if it is set.
func (c *Context) delRespHeader(key string) {
	for i := range c.respHeaders {
		if c.respHeaders[i][0] == key {
			c.dropRespHeaders(i, key)
			return
		}
	}
}

// answerable reports whether a response method of c would still write.
func (c *Context) answerable() bool { return !c.detached && !c.written }

// dropContentFields removes the content-type and content-length set on c, before
// celeris writes an error answer of its own in place of the response they
// described (celeris#1811). Where no answer can follow, the headers are left
// alone: those of a detached Context belong to its goroutine.
func (c *Context) dropContentFields() {
	if !c.answerable() {
		return
	}
	c.delRespHeader("content-type")
	c.delRespHeader("content-length")
}

// respHeader returns the value of the response header key (lowercase, as
// SetHeader stores it) set so far, or "".
func (c *Context) respHeader(key string) string {
	for _, h := range c.respHeaders {
		if h[0] == key {
			return h[1]
		}
	}
	return ""
}

// StreamReader reads all data from r (capped at 100 MB) and writes it as the
// response with the given status code and content type. It returns [HTTPError]
// with status 413 if the data exceeds 100 MB.
//
// Despite the name, StreamReader BUFFERS the entire reader before writing: it
// is not incremental. Use [Context.StreamWriter] for true streaming responses.
func (c *Context) StreamReader(code int, contentType string, r io.Reader) error {
	if keptContextCheck {
		c.panicIfKept("StreamReader")
	}
	data, err := io.ReadAll(io.LimitReader(r, int64(maxStreamBodySize)+1))
	if err != nil {
		return err
	}
	if len(data) > maxStreamBodySize {
		return NewHTTPError(413, "stream body exceeds 100MB limit")
	}
	return c.Blob(code, contentType, data)
}

// Negotiate inspects the Accept header and returns the best matching content type
// from the provided offers. Returns "" if no match. Supports quality values (q=):
// a type is weighed by the most specific range that matches it, so
// "text/html;q=0, text/*" refuses text/html and accepts the rest of text,
// and "*/*;q=0, text/html" accepts text/html alone (RFC 9110 12.5.1). Of the
// types with the highest weight, the one whose entry comes first in the header
// wins, and then the first offer: "*/*, application/json" gives the first of
// the offers, whichever it is. The offers are types without parameters, so a
// range that carries parameters ("text/html;level=1") ranks below the same
// type written without: "text/html;level=1;q=0, text/html" refuses the level-1
// variant and accepts text/html.
//
// The response then depends on Accept, so Negotiate adds Accept to the
// response's Vary header (once): a shared cache, or middleware/singleflight,
// must not hand this response to a request that asked for another type
// (celeris#912).
func (c *Context) Negotiate(offers ...string) string {
	if keptContextCheck {
		c.panicIfKept("Negotiate")
	}
	c.varyOn("Accept")
	accept := c.Header("accept")
	if accept == "" {
		if len(offers) > 0 {
			return offers[0]
		}
		return ""
	}
	return negotiate.Accept(accept, offers)
}

// Respond writes the response in the format that best matches the Accept header.
// Supported types: application/json, application/xml, text/plain.
// Falls back to JSON if no match. Like [Context.Negotiate], it names Accept
// in the response's Vary header.
func (c *Context) Respond(code int, v any) error {
	if keptContextCheck {
		c.panicIfKept("Respond")
	}
	// The answer the response method below would give, given before Negotiate
	// reads the request's Accept: a Context released while a goroutine kept it
	// no longer has the request (celeris#1598).
	if c.isWritten() {
		return ErrResponseWritten
	}
	best := c.Negotiate("application/json", "application/xml", "text/plain")
	switch best {
	case "application/xml":
		return c.XML(code, v)
	case "text/plain":
		return c.String(code, "%v", v)
	default:
		return c.JSON(code, v)
	}
}

// CaptureResponse enables response body capture for this request.
// After calling Next(), use ResponseBody() and ResponseContentType() to inspect.
// The response is written to the wire AND a copy is captured for inspection
// (ideal for loggers). Use BufferResponse to defer the wire write entirely.
func (c *Context) CaptureResponse() {
	if keptContextCheck {
		c.panicIfKept("CaptureResponse")
	}
	c.extended = true
	c.captureBody = true
}

// ResponseBody returns the captured response body, or nil if capture was not
// enabled. Available after [Context.CaptureResponse] + c.Next(), or after
// [Context.BufferResponse] + a response method (JSON, Blob, etc.).
func (c *Context) ResponseBody() []byte {
	if keptContextCheck {
		c.panicIfKept("ResponseBody")
	}
	// The backing array of capturedBody persists across pool cycles for
	// allocation reuse (see [Context.reset] — the slice header is reset
	// to len=0 instead of nil when the cap fits the retention policy).
	// Gate the return on the capture / buffered flags so callers who
	// never opted into capture still observe nil.
	if !c.captureBody && !c.buffered {
		return nil
	}
	return c.capturedBody
}

// ResponseContentType returns the captured Content-Type, or "" if none was
// captured: nothing was buffered or captured, the response is a NoContent, or
// it was written with an empty content type (c.Blob(code, "", data)). An empty
// result does not mean the response has no body: check [Context.ResponseBody].
func (c *Context) ResponseContentType() string {
	if keptContextCheck {
		c.panicIfKept("ResponseContentType")
	}
	return c.capturedType
}

// BufferResponse instructs response methods (JSON, XML, Blob, NoContent, etc.)
// to capture the response instead of writing to the wire. Multiple middleware
// layers can call BufferResponse — responses are depth-tracked and only sent
// when the outermost layer calls FlushResponse.
func (c *Context) BufferResponse() {
	if keptContextCheck {
		c.panicIfKept("BufferResponse")
	}
	c.extended = true
	c.bufferDepth++
}

// FlushResponse sends the buffered response to the wire. Each call decrements
// the buffer depth; the actual write happens when depth reaches zero.
// Returns nil if nothing was buffered. Returns ErrResponseWritten if already sent.
// Calling FlushResponse without a prior BufferResponse is a safe no-op.
func (c *Context) FlushResponse() error {
	if keptContextCheck {
		c.panicIfKept("FlushResponse")
	}
	if c.isWritten() {
		return ErrResponseWritten
	}
	if !c.buffered {
		return nil
	}
	if c.bufferDepth > 0 {
		c.bufferDepth--
	}
	if c.bufferDepth > 0 {
		return nil
	}
	c.bufferDepth = 0
	c.buffered = false
	// A buffered NoContent leaves no body and no type; replay it as NoContent.
	// A body with no type (c.Blob(code, "", data), which Adapt writes for a
	// net/http handler that sets no Content-Type) is a Blob and keeps its
	// body: the empty type alone does not say which of the two was buffered
	// (celeris#1155).
	noContent := c.capturedType == "" && len(c.capturedBody) == 0
	var err error
	if noContent {
		err = c.NoContent(c.capturedStatus)
	} else {
		err = c.Blob(c.capturedStatus, c.capturedType, c.capturedBody)
	}
	if c.sent == sentWanted && c.written {
		c.holdSent(noContent)
	}
	return err
}

// The states of Context.sent after zero, which is "not asked for".
const (
	sentWanted uint8 = iota + 1
	sentHeld
)

// holdSent keeps the headers FlushResponse's write carried, in blobHdrScratch,
// out of reach of a later SetHeader. ResponseHeaders no longer lists them after
// a Blob: it builds the wire's list in respHdrBuf, over the response's own,
// which then start two entries further on. The status, type and body are the
// captured ones.
func (c *Context) holdSent(noContent bool) {
	hs := c.respHeaders
	if n := len(hs); !noContent && n > 0 && n+2 <= len(c.respHdrBuf) && &hs[0] == &c.respHdrBuf[0] {
		hs = c.respHdrBuf[2 : 2+n]
	}
	c.blobHdrScratch = append(c.blobHdrScratch[:0], hs...)
	c.sent = sentHeld
}

// dropSent forgets that the capture is what was sent: it is about to change.
func (c *Context) dropSent() {
	if c.sent == sentHeld {
		c.sent = sentWanted
	}
}

// responseOutcome is ctxkit.ResponseOutcome. The order matters: Hijack and
// Detach leave a buffered response buffered, and a detached Context's other
// fields belong to whoever took it over.
func (c *Context) responseOutcome() ctxkit.Outcome {
	switch {
	case c.detached || c.hijacked:
		return ctxkit.Taken
	case c.written && c.sent == sentHeld:
		return ctxkit.Sent
	case c.written:
		return ctxkit.Gone
	case c.buffered:
		return ctxkit.Held
	}
	return ctxkit.Unwritten
}

// DiscardBufferedResponse decrements the buffer depth and clears any captured
// response data without writing to the wire. Used by timeout middleware to
// discard a stale buffered response before writing an error response.
func (c *Context) DiscardBufferedResponse() {
	if keptContextCheck {
		c.panicIfKept("DiscardBufferedResponse")
	}
	if c.bufferDepth > 0 {
		c.bufferDepth--
	}
	c.buffered = false
	c.dropSent()
	c.capturedBody = c.capturedBody[:0]
	c.capturedStatus = 0
	c.capturedType = ""
}

// SetResponseBody replaces the buffered response body. Only valid after
// BufferResponse + c.Next(). Used by transform middleware (compress, etc.).
//
// It marks the Context extended, so the release and the next acquire clear
// the body: called without buffering, or on a released Context, it reached the
// next request's captured body (a CaptureResponse answered by NoContent read
// it; celeris#1598).
func (c *Context) SetResponseBody(body []byte) {
	if keptContextCheck {
		c.panicIfKept("SetResponseBody")
	}
	c.extended = true
	c.dropSent()
	c.capturedBody = append(c.capturedBody[:0], body...)
}

// ResponseStatus returns the captured response status code.
func (c *Context) ResponseStatus() int {
	if keptContextCheck {
		c.panicIfKept("ResponseStatus")
	}
	return c.capturedStatus
}

// IsWritten returns true if a response has been written to the wire.
//
// It is also true once [Context.StreamWriter] has been taken, before anything
// is sent through the writer: the handler that holds it may still use it. The
// recovery and timeout middleware give such an unused response back once the
// handler has returned or panicked (celeris#835); a middleware of your own
// that must answer in that case cannot tell it apart from a committed one.
func (c *Context) IsWritten() bool {
	if keptContextCheck {
		c.panicIfKept("IsWritten")
	}
	return c.isWritten()
}

// BytesWritten returns the response body size in bytes, or 0 if no response
// was written. For NoContent responses, returns 0. For streamed responses
// (via [StreamWriter]), returns the total bytes written so far (may increase
// while streaming is in progress).
func (c *Context) BytesWritten() int {
	if keptContextCheck {
		c.panicIfKept("BytesWritten")
	}
	// Detached: not c.streamWriter, which a detached goroutine may be storing.
	if c.detached {
		if sw := c.takenWriter(); sw != nil {
			return int(sw.bytesWritten.Load())
		}
		return c.bytesWritten
	}
	if c.streamWriter != nil {
		return int(c.streamWriter.bytesWritten.Load())
	}
	return c.bytesWritten
}

// Hijack takes over the underlying TCP connection. After Hijack, the caller
// owns the connection and is responsible for closing it. Supported on all
// engines for HTTP/1.1 connections. HTTP/2 connections cannot be hijacked
// (multiplexed streams share a single TCP connection).
//
// The request's strings stay valid after Hijack, for the handler and for
// any goroutine it hands them to, and that includes the ones read BEFORE
// Hijack (celeris#733, celeris#868). On epoll and io_uring they are views of
// the receive buffer, which the engine does not give to another connection
// once the connection is hijacked: epoll and io_uring's default receive give
// up the connection's buffer, and io_uring's opt-in multishot receive mode
// (CELERIS_IOURING_MULTISHOT_RECV=1) keeps the ring buffer the request was
// read into and gives the ring a fresh one. On that mode the kept buffer's
// memory is not returned before the process exits, and it costs twice the
// ring: each slot a hijack retires is replaced by a heap buffer of the same
// size, which is live Go heap while the engine runs, and the slot's own
// pages stay mapped. Each is at most one ring's worth per worker (the ring's
// buffer count times the buffer size: at least 1024 buffers, which is 8 MiB
// at 8 KiB each), reached after about as many hijacks as the ring has buffers
// and not grown by more; the mapped pages are kept per engine start. Hijack
// also copies the request values the Context holds, as [Context.Detach]
// does, so the path, params, headers, query, cookies and body read from the
// Context after Hijack are copies.
//
// With [Config.MaxConns] set the returned net.Conn is a wrapper that holds the
// connection's slot until it is closed (or garbage collected, if it is dropped
// without a Close), and a type assertion to *net.TCPConn on it fails; its
// NetConn method returns the connection the engine accepted, a *net.TCPConn
// (on the std engine behind a TLS listener, a *tls.Conn), reached with an
// assertion to interface{ NetConn() net.Conn }. CloseWrite, CloseRead,
// SetKeepAlive, SetKeepAlivePeriod, SetNoDelay, SetLinger, SyscallConn, File,
// ReadFrom and WriteTo are forwarded. With no limit it is the *net.TCPConn
// itself.
//
// On io_uring's multishot receive mode, Hijack can fail when the engine's
// submission queue is full: the receive still armed on the socket has to be
// cancelled before the socket can be handed over, and the cancel needs a free
// queue entry. The connection is then left untouched and still the engine's,
// so the handler can answer the request (a 503, say) and the connection goes
// on serving. The failure is transient under engine back-pressure.
//
// A response an earlier request on the same connection already wrote, and
// that is still queued in the engine when a later pipelined request hijacks,
// is sent to the peer before the connection is handed over. The native
// engines do that without waiting: if the socket's send buffer does not take
// the whole reply now (a peer that reads slowly), Hijack fails with the
// connection untouched and the reply still queued, as above, rather than
// dropping the reply or blocking the event loop. If writing the queued reply
// fails because the peer is gone, Hijack fails and the engine closes the
// connection.
//
// Hijack on a Context that has been detached ([Context.Detach]) returns
// [ErrHijackAfterDetach]: the connection is the detaching middleware's.
// Hijack first, then Detach, is allowed. The other errors are not exported:
// treat any Hijack error as "answer the request".
func (c *Context) Hijack() (net.Conn, error) {
	if keptContextCheck {
		c.panicIfKept("Hijack")
	}
	if c.detached {
		return nil, ErrHijackAfterDetach
	}
	if c.isWritten() {
		return nil, errors.New("celeris: cannot hijack after response written")
	}
	h, ok := c.stream.ResponseWriter.(stream.Hijacker)
	if !ok {
		return nil, ErrHijackNotSupported
	}
	if c.beforeSend.Load() != nil {
		if err := c.runBeforeSend(); err != nil {
			return nil, err
		}
	}
	// Before the engine lets go of the connection, and so of its receive
	// buffer (celeris#733).
	c.cloneRequestValues()
	conn, err := h.Hijack(c.stream)
	if err != nil {
		return nil, err
	}
	c.written = true
	c.hijacked = true
	return conn, nil
}

// UpgradeWebSocket installs a data delivery callback for engine-integrated
// WebSocket support. After the HTTP 101 upgrade is sent and Detach is called,
// subsequent data arriving on the connection is delivered to the callback
// instead of being parsed as HTTP. Returns false if the engine does not
// support integrated WebSocket (e.g. std engine), in which case the caller
// should fall back to [Context.Hijack].
//
// The callback is invoked on the engine's event loop thread and must not
// block. Typically it writes to an [io.PipeWriter].
//
// Call ordering for engine-integrated WebSocket setup:
//  1. UpgradeWebSocket(deliveryFn) — installs the data callback
//  2. SetWSErrorHandler / SetWSIdleDeadline / SetWSDetachClose
//     (optional, but install BEFORE Detach to avoid losing pre-existing
//     engine errors that fire as soon as Detach completes)
//  3. Detach() — engine takes ownership of the connection
//  4. WSRawWriteFn() — returns the raw write fn (Hijack-like; nil before Detach)
//  5. WSReadPauser() — returns engine pause/resume callbacks (after Detach)
//
// If UpgradeWebSocket returns true, the handler must call Detach before it
// returns. Without Detach, the delivery function never receives data.
func (c *Context) UpgradeWebSocket(delivery func(data []byte)) bool {
	if keptContextCheck {
		c.panicIfKept("UpgradeWebSocket")
	}
	if c.released() {
		return false // not supported: the request is over (celeris#1598)
	}
	if c.stream.OnWSUpgrade == nil {
		return false
	}
	// The upgrade answer is written by the caller, past this Context's response
	// methods. A refused send reads as "not supported": the caller falls back
	// to Hijack, which asks the function again. What the function answers the
	// second time is its own business: the session's lets a send through after
	// it refused one, so that the error handler's answer is not refused too,
	// and a WebSocket opened behind a failing session store carries no cookie.
	if c.beforeSend.Load() != nil {
		if err := c.runBeforeSend(); err != nil {
			return false
		}
	}
	c.stream.OnWSUpgrade(delivery)
	// The connection is the WebSocket's from here: the 101 is written past this
	// Context's response methods. Marked upgraded, for two users. A StreamWriter
	// then sends no implicit head, adds no Context headers and, once detached,
	// gives no empty answer, so that no HTTP head of its own goes on an upgraded
	// connection (celeris#1770); nothing else (written, the error answers, Blob
	// and the others) changes. And once per request, releaseUpgrade is
	// registered: it clears the WebSocket hooks if the request ends without
	// Detach (celeris#1775).
	if !c.upgraded {
		c.upgraded = true
		c.OnRelease(c.releaseUpgrade)
	}
	return true
}

// SetWSDetachClose installs a callback that the engine invokes when it
// closes a detached connection (timeout, error, shutdown). This allows
// detached-stream middleware (WebSocket, SSE) to unblock its handler
// goroutine: WebSocket closes its io.Pipe and data channel, SSE cancels
// Client.Context() (celeris#494).
//
// The callback runs on the engine thread under the connection's detach
// mutex and must not block, take middleware locks, or call back into the
// StreamWriter / raw write function.
//
// May be called either before or after [Context.Detach] — the underlying
// H1State.OnDetachClose field is just stored; the engine reads it when
// firing the close. Installing it BEFORE Detach is preferred so a peer
// RST landing in the Detach race window is not lost. On the std engine
// the callback is backed by context.AfterFunc on the request context, so
// it fires when the client connection closes or when ServeHTTP returns
// (also for an h2c stream there). No-op on HTTP/2 streams on the native
// engines.
func (c *Context) SetWSDetachClose(fn func()) {
	if keptContextCheck {
		c.panicIfKept("SetWSDetachClose")
	}
	if c.released() {
		return
	}
	if c.stream.OnWSDetachClose != nil {
		c.stream.OnWSDetachClose(fn)
	}
}

// WSRawWriteFn returns the raw write function for WebSocket frames,
// bypassing chunked encoding. Returns nil if not available (e.g., before
// Detach or on the std engine). Must be called AFTER [Context.Detach].
func (c *Context) WSRawWriteFn() func([]byte) {
	if keptContextCheck {
		c.panicIfKept("WSRawWriteFn")
	}
	if c.released() {
		return nil
	}
	if c.stream.OnWSRawWrite == nil {
		return nil
	}
	fn := c.stream.OnWSRawWrite()
	if fn != nil && c.detached {
		// The connection is this request's own from here: done neither closes
		// it nor sends on it (ownsConn, celeris#1768).
		c.rawTaken = true
	}
	return fn
}

// ownsConn reports whether the request took its connection for itself:
// UpgradeWebSocket returned true, or WSRawWriteFn gave a detached request the
// raw write function. No answer of the server's own goes on such a connection,
// and done does not close it. rawTaken is read only on a detached Context:
// Detach clears it, and the release does not.
func (c *Context) ownsConn() bool { return c.upgraded || (c.rawTaken && c.detached) }

// SetWSErrorHandler installs a handler that the engine calls when an error
// ends the connection. The WebSocket middleware uses it to return the cause
// from the next Read or Write. The SSE middleware uses it to cancel
// Client.Context().
//
// The handler receives the cause. It is an error that matches [io.EOF] when
// the peer closed the connection, a [syscall.Errno] when a read or a send
// failed (a reset, a broken pipe), or an error that matches [ErrStreamRefused]
// when the engine refused bytes of a write because too much was unsent. When
// the connection ends after a request, the cause is the verdict of that
// request. It is the engine's error for a request it could not read, or the
// close verdict of a request that asked for Connection: close, or of a
// response that said it, such as the server's own close at shutdown. That close
// is no failure and the handler is still called. The close that follows done
// does not call it. Test for these with [errors.Is] and [errors.As], not on the
// concrete type.
//
// The engine calls it before it closes the connection, and before the function
// given to [Context.SetWSDetachClose] runs. The close at the idle deadline set
// with [Context.SetWSIdleDeadline] does not call it and runs the detach-close
// function only.
//
// The handler stays installed across the requests of a keep-alive connection.
// A later call replaces it, and a nil handler removes it. It is also removed
// when a request for which UpgradeWebSocket returned true ends without Detach
// or Hijack.
//
// The call holds the connection's detach mutex when the connection has one.
// A connection that has not detached and is served without async handlers has
// none, and the call runs on the engine's loop thread. Otherwise the call
// comes from the engine's thread, or from the goroutine that wrote, such as
// when the engine refuses that write. The handler must not block, take
// middleware locks, or call back into the StreamWriter or the raw write
// function.
//
// On epoll and io_uring the handler is called for a receive error, the peer's
// EOF and a send error. This holds whether or not the connection has called
// [Context.Detach], or is served with [Config.AsyncHandlers] or a [Route.Async]
// route. The adaptive engine runs both and follows the same rule. Errors of a
// request are the exception: they reach the handler only when the engine's
// thread read the request. A request that the dispatch goroutine of an async
// connection read, and that ends in an error, does not call it. Nor does a
// failed write of that goroutine's response.
//
// The handler can be called more than once for one connection. For example,
// when the peer of a detached connection that is not a WebSocket half-closes,
// epoll calls it without closing the connection, and the read error that
// follows calls it again. On io_uring a send that fails after the connection
// has seen a receive end can add a second call. Write the handler so that a
// second call does no harm.
//
// The std engine and HTTP/2 streams have no hook: this call does nothing there
// and the handler is never called.
//
// Call it on the handler's own goroutine and before [Context.Detach], as the
// middleware do. A call from another goroutine, or after Detach, can race with
// the engine's reads of the handler, and an error that arrives before the
// handler is installed is not reported.
func (c *Context) SetWSErrorHandler(fn func(error)) {
	if keptContextCheck {
		c.panicIfKept("SetWSErrorHandler")
	}
	if c.released() {
		return
	}
	if c.stream.OnWSSetError != nil {
		c.stream.OnWSSetError(fn)
	}
}

// WSReadPauser returns the engine's pause/resume callbacks for inbound
// WebSocket data, or (nil, nil) if the engine does not support TCP-level
// backpressure (e.g. std). Must be called AFTER [Context.Detach]. The
// returned callbacks are safe to call from any goroutine.
func (c *Context) WSReadPauser() (pause, resume func()) {
	if keptContextCheck {
		c.panicIfKept("WSReadPauser")
	}
	if c.released() {
		return nil, nil
	}
	if c.stream.OnWSReadPauser == nil {
		return nil, nil
	}
	return c.stream.OnWSReadPauser()
}

// SetWSIdleDeadline sets the absolute deadline (Unix nanoseconds) at which
// the engine should close this detached connection. Used by the WebSocket
// middleware to enforce IdleTimeout on the engine path. Pass 0 to clear the
// deadline. That does not undo the close that follows done.
// May be called repeatedly to extend the deadline. No-op on engines that
// do not support engine-integrated WebSocket.
func (c *Context) SetWSIdleDeadline(ns int64) {
	if keptContextCheck {
		c.panicIfKept("SetWSIdleDeadline")
	}
	if c.released() {
		return
	}
	if c.stream.OnWSSetIdleDeadline != nil {
		c.stream.OnWSSetIdleDeadline(ns)
	}
}

// EngineSupportsAsyncDetach reports whether the active engine has the
// machinery to keep the connection alive after the request handler
// returns. True for an HTTP/1.1 connection on the native engines (epoll,
// io_uring) and where an OnDetach hook is wired; false for an HTTP/2 stream (no
// hook) and on the std engine (where the response ends when the handler returns).
//
// Middleware that spawns a goroutine to drive a long-lived stream
// (Server-Sent Events, WebSocket, chunked progress) should consult
// this before returning from the request handler:
//
//   - true:  return nil from the handler; the spawned goroutine writes
//     via the engine's guarded write path and the engine flushes.
//   - false: the spawned goroutine must complete before the handler
//     returns (e.g. block on a done channel); otherwise the
//     net/http server treats the response as finished and may
//     close the conn underneath the still-running goroutine.
//
// A goroutine that does write on std after the handler returned (a Detach
// without this check, or no Detach at all) does not crash the process and
// cannot reach another response: a call of a StreamWriter that its handler took
// returns [ErrStreamEnded] and sends nothing. The call that is inside net/http
// when the handler returns is cut (the client sees a truncated body). This
// holds for the writer of a request that took a StreamWriter; a request that
// wrote with [Context.Blob] or [Context.JSON] has no writer to keep.
//
// Added in celeris v1.4.4 to fix the engine asymmetry that caused
// goceleris/probatorium#103 to file celeris#273: SSE responses were
// hanging on native engines because the middleware ran the user
// handler inline and blocked the worker thread.
func (c *Context) EngineSupportsAsyncDetach() bool {
	if keptContextCheck {
		c.panicIfKept("EngineSupportsAsyncDetach")
	}
	return c != nil && c.stream != nil && c.stream.OnDetach != nil
}

// Detach removes the Context from the handler chain's lifecycle.
// After Detach, the Context will not be released when the handler returns.
// The caller MUST call the returned done function when finished with the Context —
// failure to do so permanently leaks the Context from the pool.
// Call it on every path, also when the handler returns an error. Without it,
// an HTTP/1.1 client on epoll, io_uring or Adaptive that has not got its whole
// response waits until the server shuts down.
// This is required for streaming responses on native engines where the handler
// must return to free the event loop thread.
//
// On epoll, io_uring and Adaptive, Shutdown does not wait for a detached
// HTTP/1.1 request. It sends what is queued and closes the connection, so a
// response still being written is cut. Finish such work before you call
// Shutdown.
//
// Detach is the way to keep writing the response after the handler returns: a
// Context is valid until its handler returns, unless it was detached before
// that, and then until done is called. Over HTTP/1.1 on epoll, io_uring and
// Adaptive, a response of a [StreamWriter] that nothing closed is completed
// once done has been called and the handler has returned without an error.
//
// On epoll, io_uring and Adaptive, an HTTP/1.1 request that has sent no final
// response once both have happened gets an empty 200 with the response
// headers set before Detach. That holds without a StreamWriter too. If the
// handler returned an error or panicked after Detach, the client gets the
// error's status, or 500, with the default error body instead. A custom error
// handler runs for a returned error, but it cannot write the response unless
// it takes the StreamWriter. On std
// and over HTTP/2 the response ends when the handler returns. A handler that
// failed before anything was sent is answered in the same way there. Finish
// writing before done, and close a stream that wraps the writer. Only the
// handler itself may still write after done, through a StreamWriter taken
// before it, until it returns. After that a Write, Flush or WriteHeader
// returns [ErrStreamEnded]
// and sends nothing. Do not call done while a Close is running. To keep
// reading the request only, use [Context.Copy] instead. Any other use of the
// Context after its handler returned is a mistake: in a race or validation
// build every method called on it then panics (a detached Context is exempt
// until done is called and the handler has returned); in other builds the
// call is not detected and can act on another request.
//
// A StreamWriter call made after its request has ended (its handler returned
// without [Context.Detach]) returns an error and sends nothing, on every engine.
// A call from another goroutine that races the handler's return is not covered:
// one that passed its refusal check just before the request ended can still
// write; finish the stream or Detach before returning (celeris#1575).
//
// On the std engine, Detach changes how the request's timeouts apply. net/http
// arms one write deadline for the whole response (WriteTimeout); Detach clears
// it for this request, so the stream is not cut at WriteTimeout, as it is not
// on the native engines. ReadTimeout never cuts a stream there: net/http has
// stopped it by the time the handler runs. In its place, each Write or Flush
// of the detached stream fails if it has not finished within WriteTimeout (a
// client that stays connected and reads nothing ends the stream that way, once
// the kernel's send buffer for the connection is full; no bound at
// WriteTimeout -1), and when Shutdown's budget runs out the writes of the
// streams still running fail. A handler that detaches for a long-poll or a
// stream of its own gets the same. The writes may come from more than one
// goroutine; on std they are serialized (one at a time), and the bound is kept
// per stream. The native engines apply neither timeout to a detached connection as
// a whole: ReadTimeout and IdleTimeout not at all, WriteTimeout only as "no
// progress for WriteTimeout" on the bytes the engine has queued for the peer
// (see [Config.WriteTimeout]).
//
// There, a response that is not detached and says Connection: close ends its
// connection once it has been sent. In io_uring's unsupported fixed-files
// mode the header does not end the connection (celeris#1699).
//
// On the native engines a detached HTTP/1.1 request is the last one on its
// connection. If the client sends more bytes before done, the connection can
// be closed and the rest of the response lost. A response head written after
// Detach says Connection: close. Once the handler has returned and done has
// been called, the engine sends the queued bytes and closes the connection.
// A client that takes none of them for WriteTimeout (5 seconds when it is
// off, and at least 5 seconds on io_uring) is closed without them.
//
// done neither answers nor closes a connection that was hijacked, one for
// which [Context.UpgradeWebSocket] returned true, or one for which
// [Context.WSRawWriteFn] returned a function. [Context.SetWSIdleDeadline]
// closes the last two.
//
// On the native engines a client that closes its sending side is taken to have
// left. Its detached connection can be closed before the response is written.
//
// [Context.Hijack] after Detach returns [ErrHijackAfterDetach]. Detach after a
// successful [Context.Hijack] only keeps the Context out of the
// pool until done is called. The connection is the caller's by then, so no
// engine hook runs and no deadline is set on it (on epoll the hook would run
// against connection state the hijack has released).
//
// Detach copies the request values the Context holds, so they stay valid
// after the handler returns (on HTTP/2 the headers and the body are the
// exception, see below): the headers, method, path and query, the route
// params, the parsed query and cookies, the Host, the strings stored with
// SetRequestID, SetClientIP, SetHost, SetScheme and SetString, the request
// body (so Body, FormValue, Bind and BodyReader called after Detach read the
// request), and the response headers set so far (middleware echo request
// headers into them). It cannot copy what was read out of the Context before
// the call (a string, a Body slice, a BodyReader), values stored with
// [Context.Set], or values in the std context ([Context.Context],
// [Context.SetContext]), which a detached WebSocket or SSE stream keeps as
// its own context: on epoll and io_uring those may still refer to the
// connection's receive buffer, so whoever stores them must clone them.
//
// A final head that a detached [StreamWriter] sends carries the response
// headers that were set before Detach. A header set on the Context later does
// not reach it: give it to [StreamWriter.WriteHeader].
//
// On HTTP/2 the engine ends the stream when the handler returns, detached or
// not, so [Context.Context] is cancelled then; it stays the request's
// context, cancelled, when called after that.
//
// On the std engine and on HTTP/2 a goroutine that reads the request after the
// handler returned (Header, Body and the like) races with the stream's reset:
// it reads before the handler returns, as above, or may see empty values. (On
// native HTTP/1 the detached stream is kept for the goroutine.)
//
// What the Context reads from the stream at call time is not the request's
// after that: Header, RequestHeaders, Body, RemoteAddr and the :authority Host
// read from a stream that has been reset, so they may return empty values, and
// never another request's (a detached stream is not handed to another
// request). A goroutine that needs the headers or the body of an HTTP/2
// request reads them before the handler returns. [Context.NoContent] (and
// [Context.Redirect]), like [Context.Blob], return [ErrDetached], and a
// [Context.StreamWriter] taken after that returns a writer whose calls all
// fail.
func (c *Context) Detach() (done func()) {
	if keptContextCheck {
		c.panicIfKept("Detach")
	}
	if c.detached {
		return func() {} // already detached — return no-op done
	}
	if c.released() {
		// Released (a goroutine kept the Context past its handler): the
		// request is over and its stream is the read-only stand-in. Nothing to
		// detach; a no-op done, and the Context is not marked detached
		// (celeris#1598).
		return func() {}
	}
	c.cloneRequestValues()
	// On HTTP/2 Context() asks the stream for its context, and the H2
	// processor releases the stream when the handler returns, detached or
	// not. Keep this use's context now, so a c.Context() after that is still
	// this request's, cancelled when the stream is released, and does not
	// read the stream (celeris#836).
	if c.ctx == nil && c.stream != nil {
		c.ctx = c.stream.Context()
	}

	c.extended = true
	// The Context is marked detached (c.detached) and given its detachDone
	// only after the engine hooks below have returned: recoverAndRelease
	// waits on detachDone for every detached Context. An OnDetach (or
	// StreamDetached) that panics never returns the done func, so no
	// goroutine will ever own the Context; with the mark not yet set, the
	// request ends as an ordinary one that panicked. recoverAndRelease
	// answers it with a 500, records its real status and elapsed time, and
	// releases the Context as for any request, with the CachedCtx check: on
	// a native HTTP/1 connection that stays open the stream still caches
	// this Context, and returning it to contextPool then would give it two
	// owners (celeris#512). A handler that recovers the panic and calls
	// Detach again runs the hooks again. The stream was marked detached
	// above the hooks (an HTTP/2 stream is then not pooled when it is
	// released: one allocation, only after an engine fault). (#889 item 33)
	//
	// The use this Context is detached from. Its goroutine can outlive the
	// handler, and on HTTP/2 the stream goes back to the pool then: the token
	// lets StreamWriter tell the stream's next use from this one, and the mark
	// keeps the pool from handing the stream to another request while this
	// Context still points at it (celeris#904).
	c.detachGen = c.stream.Gen()
	c.stream.MarkDetached()
	// A hijacked connection is the caller's: the engine has let go of it, and
	// on epoll its OnDetach hook would run against the connection state the
	// hijack released (a nil dereference, and a detached count that never
	// ends). The Context is still detached below, so a goroutine that holds it
	// keeps it past the handler.
	if !c.hijacked {
		if c.stream.OnDetach != nil {
			c.stream.OnDetach()
		}
		// The std engine's writer clears the write deadline net/http armed for
		// the request, so a detached stream (SSE) is not cut at WriteTimeout,
		// as it is not on the native engines (celeris#855); the per-write
		// stall bound takes its place. The read deadline is left alone:
		// net/http has stopped it by the time the handler runs. Here, not in
		// OnDetach, which std leaves nil: EngineSupportsAsyncDetach reads it.
		if dn, ok := c.stream.ResponseWriter.(stream.DetachNotifier); ok {
			dn.StreamDetached()
		} else if dn, ok := c.stream.ResponseWriter.(stream.DetachOnNotifier); ok {
			// ToHandler's writer (celeris#1615).
			dn.StreamDetachedOn(c.stream)
		}
	}
	ch := make(chan struct{})
	c.detachDone = ch
	// A real copy, not the slice with its capacity cut: SetHeader replaces a
	// value in place. The strings are cloneRequestValues' copies, which nothing
	// writes to.
	snap := &detachSnapshot{headers: slices.Clone(c.respHeaders)}
	c.detachSnap = snap
	if sw := c.streamWriter; sw != nil {
		c.publishWriter(sw) // taken before Detach
	}
	c.detachNative = !c.hijacked && c.stream.OnDetach != nil
	c.rawTaken = false // WSRawWriteFn's mark is this detached use's
	c.detached = true
	return func() {
		// A detached native HTTP/1 request that never began its response is
		// answered here when the handler has already returned (answerOnDone),
		// before the snapshot, so that it records the 200 (in the snapshot: not
		// in the Context's field, which the handler goroutine's middleware
		// read); else by the completion (completeDetached), which records it.
		// The cheap tests first: a detached request that took no writer (the
		// WebSocket upgrade) pays one load and a branch, and one whose writer wrote
		// bytes (an SSE stream) has begun and pays three. answerOnDone keeps the
		// guards that make a second done, or one after the release, write nothing.
		//
		// The response ends once done has been called and the handler has
		// returned (celeris#1770): whichever comes last stops the writers
		// (endDetached's steps). A done before the return leaves them as they
		// were, so that what the handler's goroutine still writes, a deferred
		// Close or trailer, is sent. A response that began and was not closed
		// is completed after both (completeDetached). recover is non-nil only
		// when done is itself the deferred call of a panicking goroutine: the
		// body is then cut, not completed, the writers stop at once, and the
		// panic goes on below.
		answered := false
		var panicked any
		if c.streamTakenOnly {
			if panicked = recover(); panicked != nil && c.detachDone == ch {
				c.donePanicked = true
				// HTTP/2: reset, not ended, at the handler's return. Under the
				// use lock: a stream whose handler has returned may be reset.
				if st := c.stream; st.UseLock(c.detachGen) == nil {
					st.FailResponse()
					st.UseUnlock()
				}
			}
		}
		// Not by a second done that finds the Context serving another request
		// (detachDone). Store, then load: see detachSnapshot.
		last := false
		if c.detachDone == ch {
			snap.doneCalled.Store(true)
			last = snap.returned.Load() || panicked != nil
		}
		if last {
			// Before the empty answer and before close(ch), which starts the
			// completion.
			c.markEndByDone(ch)
			if c.streamTakenOnly {
				if sw := c.streamWriter; sw != nil && sw.bytesWritten.Load() == 0 {
					answered = c.answerOnDone(ch)
				}
			}
			c.refuseAtDone(ch)
		} else if c.detachDone == ch {
			c.guardWriters(snap)
		}
		// Snapshot status + elapsed BEFORE close so the metrics goroutine
		// can read these without racing late writes from a handler that
		// touches Context fields after calling done() (contract violation
		// but observed in practice with deferred logger blocks). Heap-
		// allocated only on the Detach slow path so non-detached requests
		// don't pay the field cost in every pooled Context.
		// From startTimeNs when HandleStream set it: startTime is then still
		// the zero Time (StartTime materializes it lazily), and
		// time.Since(c.startTime) was ~292 years on the native HTTP/1
		// engines. One clock read either way.
		// A Context that did not go through HandleStream has neither set; it
		// records a meaningless value, which nothing in production reaches.
		var elapsed time.Duration
		if !c.startTime.IsZero() {
			elapsed = time.Since(c.startTime) // monotonic, as before
		} else {
			elapsed = time.Duration(mono.Now() - c.startTimeNs)
		}
		status := c.statusCode
		if answered {
			status = 200
		}
		// Into the snapshot Detach allocated, if the Context is still this
		// request's (a second done closes a closed channel below and panics).
		if snap := c.detachSnap; snap != nil && c.detachDone == ch {
			snap.status, snap.elapsed = status, elapsed
		}
		close(ch)
		if panicked != nil {
			panic(panicked)
		}
	}
}

// cloneRequestValues copies every request value the Context holds that can be
// a view of the engine's receive buffer, for [Context.Detach] and
// [Context.Hijack]: after either, the handler, or a goroutine it starts, can
// keep using those values after the engine has received into, or given
// away, the buffer they view.
func (c *Context) cloneRequestValues() {
	// Materialize any unsafe string headers (zero-copy H1 headers backed by
	// the connection's read buffer) before the handler returns and the buffer
	// is reused for the next recv. Pseudo-header keys are string literals
	// (safe), but their values (:authority, :path for non-"/" paths, :method
	// for non-standard methods) may be UnsafeString backed by the buffer.
	c.stream.MaterializeHeaders()
	for i, h := range c.stream.Headers {
		if len(h[0]) > 0 && h[0][0] == ':' {
			c.stream.Headers[i][1] = strings.Clone(h[1])
			continue
		}
		c.stream.Headers[i][0] = strings.Clone(h[0])
		c.stream.Headers[i][1] = strings.Clone(h[1])
	}
	// Also materialize extracted fields that may reference the buffer.
	c.method = strings.Clone(c.method)
	c.path = strings.Clone(c.path)
	c.rawQuery = strings.Clone(c.rawQuery)
	c.materializeRequestViews()
}

// materializeRequestViews clones, for [Context.Detach] and [Context.Hijack],
// the request-derived strings the Context keeps outside the header slice and
// the method, path and raw query: the route params, the parsed query and cookie caches, the H1
// Host, the strings middleware store on the Context from request headers
// (request ID, client-IP/host/scheme overrides, SetString values), the
// request body, and the response headers set so far.
//
// On epoll and io_uring each of these can be a view of the engine's receive
// buffer, which is safe to compare while the request is handled and unsafe to
// keep after it: a detached Context outlives the handler, and the engine keeps
// receiving into that buffer (celeris#718; celeris#714 is the same defect in
// the WebSocket middleware). The params are substrings of the path, the
// caches are substrings of the raw query and the Cookie header, and Host
// reads Stream.Authority, which the H1 parser sets to a view of the Host
// header. Values stored with [Context.Set] are opaque and are not copied.
func (c *Context) materializeRequestViews() {
	for i := range c.params {
		c.params[i].Value = strings.Clone(c.params[i].Value)
	}
	if c.queryCached && len(c.queryCache) > 0 {
		qc := make(url.Values, len(c.queryCache))
		for k, vs := range c.queryCache {
			cp := make([]string, len(vs))
			for i, v := range vs {
				cp[i] = strings.Clone(v)
			}
			qc[strings.Clone(k)] = cp
		}
		c.queryCache = qc
	}
	for i, kv := range c.cookieCache {
		c.cookieCache[i] = [2]string{strings.Clone(kv[0]), strings.Clone(kv[1])}
	}
	c.stream.Authority = strings.Clone(c.stream.Authority)
	c.requestID = strings.Clone(c.requestID)
	c.clientIPOverride = strings.Clone(c.clientIPOverride)
	c.hostOverride = strings.Clone(c.hostOverride)
	c.schemeOverride = strings.Clone(c.schemeOverride)
	for k, v := range c.stringKeys {
		c.stringKeys[k] = strings.Clone(v)
	}
	// The body. The native H1 engines install it as a slice of the receive
	// buffer (internal/conn/h1.go, SetRawBody), and Body, FormValue, Bind and
	// BodyReader read it lazily. Copied only when there is one, and only
	// where the handler can return before the stream ends (OnDetach is set):
	// elsewhere the handler outlives the stream, and std's body is a heap
	// copy already. A GET upgrade or stream pays nothing.
	if c.stream.OnDetach != nil {
		if b := c.stream.GetData(); len(b) > 0 {
			c.stream.SetRawBody(bytes.Clone(b))
		}
	}
	// The response headers set so far: middleware echo request headers into
	// them (requestid's x-request-id, cors's access-control-allow-origin),
	// and a detached goroutine serializes them when it writes the response
	// head, from the copy of the list Detach takes (headHeaders), which holds
	// these strings.
	cloneHeaderPairs(c.respHeaders)
}

// cloneHeaderPairs replaces every key and value of hs, in place, with a copy.
// The copies share one buffer, so this is one allocation however many headers
// there are. The buffer is never written after it is filled, so the strings
// cut from it stay immutable.
func cloneHeaderPairs(hs [][2]string) {
	n := 0
	for _, h := range hs {
		n += len(h[0]) + len(h[1])
	}
	if n == 0 {
		return
	}
	buf := make([]byte, 0, n)
	for i := range hs {
		hs[i][0] = appendClone(&buf, hs[i][0])
		hs[i][1] = appendClone(&buf, hs[i][1])
	}
}

// appendClone appends s to *buf and returns the appended bytes as a string.
// *buf must have room for s: the append must not move the buffer, or strings
// returned earlier would keep the old one.
func appendClone(buf *[]byte, s string) string {
	if s == "" {
		return ""
	}
	off := len(*buf)
	*buf = append(*buf, s...)
	return unsafe.String(&(*buf)[off], len(s))
}

// StreamWriter provides incremental response writing. Obtained via [Context.StreamWriter].
// Bytes written through the StreamWriter are tracked and reflected in
// [Context.BytesWritten]. The counter uses atomic operations and is safe
// for use from a detached goroutine. Its other methods are not: calls on one
// StreamWriter must not be concurrent (the HTTP/1 writer keeps the first error
// of a response for the calls after it), so a handler that shares one between
// goroutines serialises them. The StreamWriters taken on one request count as
// one for this rule, and so do taking one and calling done.
//
// After a Close that returned nil the response is over, on every engine and
// protocol. A Close before any WriteHeader, Write or Flush ends the response with
// the empty 200 that a handler which sends nothing gets. While the request lasts,
// Write, Flush and Close then send nothing and return a nil error, and
// [StreamWriter.BytesWritten] still counts what Write was given. WriteHeader
// sends nothing and returns [ErrStreamEnded]. A StreamWriter taken on the same
// request after that Close behaves the same way.
//
// A Write or Flush before any WriteHeader first sends a 200 head with the
// response headers set on the Context.
//
// A StreamWriter call made after its request has ended (its handler returned
// without [Context.Detach]) returns an error and sends nothing, on every engine.
// A call from another goroutine that races the handler's return is not covered:
// one that passed its refusal check just before the request ended can still
// write; finish the stream or Detach before returning (celeris#1575).
type StreamWriter struct {
	// refused, when set, holds the error every call returns, touching nothing:
	// the writer of a Context whose stream's use was over when the writer was
	// asked for (celeris#904), one whose first use a before-send function
	// refused, and every writer of a request that has ended (the handler
	// returned without Detach, or a detached request's done was called):
	// the Context's release stores it, on the goroutine that ran the handler,
	// before the connection's next request is read (celeris#1598). Atomic:
	// a goroutine that kept the writer reads it while the release stores it.
	// First in the struct: the test each call makes first loads it with no
	// offset to add (one instruction on arm64).
	//
	// A Close that returned nil stores errClosed in it, for this writer and for
	// the other writers of the request (Context.closeWriters, celeris#1766): a
	// refusal of its own that Write, Flush, Close and WriteHeader answer as the
	// documented behaviour after Close (nil, nil, nil, ErrStreamEnded), that
	// Unsent, abortWrite, abortedByUs and WaitDrain do NOT take for a refusal,
	// and that the request's end replaces with errStreamEnded
	// (endStreamWriters).
	refused  atomic.Pointer[error]
	streamer stream.Streamer
	stream   *stream.Stream
	// use, when set, is the streamer taken as a stream.UseStreamer and gen the
	// stream's use token from when the writer was made: on HTTP/2 the stream
	// ends when the handler returns, and a call that arrives later is refused
	// instead of acting on whatever the pooled stream serves next
	// (celeris#904).
	use stream.UseStreamer
	gen uint64
	// prev is the writer taken before this one on the same request (a
	// handler may call Context.StreamWriter more than once): the release
	// refuses them all.
	prev         *StreamWriter
	bytesWritten atomic.Int64
	// ctx is the Context the writer was taken from: its streamUsed is shared by
	// every StreamWriter taken on the request, set by the first WriteHeader,
	// Write, Flush or Close (from then on the response may be on the wire,
	// celeris#835), and its before-send functions run at that first use
	// (ctxkit.BeforeSend). A pointer to the Context, not a field of its own:
	// StreamWriter stays in its 80-byte allocation class for every streamed
	// response, and stays comparable.
	ctx *Context
}

// markUsed records that this request's response may have reached the wire, for
// WriteHeader and Close. A load first, so a stream of writes does not store on
// every chunk: the already-used case is the same few instructions as before
// celeris#1770 (this function is not inlined, as before, and Write and Flush call
// markUsedImplicit, the same function for the first use that is implicit). The
// first use is firstUse's, cold.
//
//go:noinline
func (sw *StreamWriter) markUsed() error {
	if !sw.ctx.streamUsed.Load() {
		return sw.firstUse(false)
	}
	return nil
}

// headerRefused is WriteHeader on a writer that holds a refusal. Cold.
//
//go:noinline
func (sw *StreamWriter) headerRefused(r *error, status int, headers [][2]string) error {
	if late(r) {
		var err error
		if now := sw.lateCall(r, func() { err = sw.WriteHeader(status, headers) }); now != nil {
			return *now
		}
		return err
	}
	return *r
}

// interimHead is WriteHeader for a 1xx head (not 101, which is final). It is a
// use of the writer like any other (the before-send functions run at the first),
// but the final head is still owed: with no final head sent before it, the
// response stays not used (interimOnly), so the next Write, Flush or Close sends
// the 200 with the Context's headers, as for a writer that sent nothing
// (celeris#1770). Cold.
//
//go:noinline
func (sw *StreamWriter) interimHead(status int, headers [][2]string) error {
	c := sw.ctx
	owed := !c.streamUsed.Load()
	if err := sw.markUsed(); err != nil {
		return err
	}
	var err error
	if sw.use != nil {
		err = sw.use.WriteHeaderUse(sw.stream, sw.gen, status, headers)
	} else {
		err = sw.streamer.WriteHeader(sw.stream, status, headers)
	}
	if owed && err == nil {
		c.interimOnly.Store(true)
		c.streamUsed.Store(false)
	}
	return err
}

// markUsedClose is markUsed for Close: after only interim heads, the first use
// that follows is implicit, and sends the final head (celeris#1770). Its
// already-used path is markUsed's.
//
//go:noinline
func (sw *StreamWriter) markUsedClose() error {
	if c := sw.ctx; !c.streamUsed.Load() {
		return sw.firstUse(c.interimOnly.Load() && sw.refused.Load() == nil)
	}
	return nil
}

// markUsedImplicit is markUsed for Write and Flush: a first call that is not a
// WriteHeader sends the implicit 200 head (celeris#1770). Its already-used path
// is markUsed's.
//
//go:noinline
func (sw *StreamWriter) markUsedImplicit() error {
	if !sw.ctx.streamUsed.Load() {
		return sw.firstUse(true)
	}
	return nil
}

// firstUse is the first use of the response through a StreamWriter (cold: once per
// request). It runs the Context's before-send functions; one that refuses leaves
// the writer unused (the error is still answered, celeris#835) and refused for
// good: every later call on it returns the same error and sends nothing. With
// implicit (Write, Flush), after them and before the response is marked used, it
// sends the implicit 200 head, only when the writer was taken on a response that
// had not been written (c.streamTakenOnly), and not after Hijack (c.hijacked) or
// UpgradeWebSocket or WSRawWriteFn (ownsConn) (celeris#1770). A writer taken after a response
// written whole (c.String and the like) is born closed and does not get here
// (celeris#1766). A Close first is not implicit: its answer is celeris#1766's.
//
//go:noinline
func (sw *StreamWriter) firstUse(implicit bool) error {
	c := sw.ctx
	if !c.streamUsed.Load() {
		// On HTTP/2 a first call that arrives once the stream has ended is
		// refused: this check comes first, whether or not a function is
		// pending, or the store of the used flag below would mark the next
		// request's writer as used and skip its before-send functions
		// (celeris#904). A call that lands after the Context is reused but
		// before the stream has ended is not refused; it is the invalid shape
		// of a call after the request ended without Detach, which is invalid
		// on every engine.
		if sw.use != nil {
			if _, live := sw.stream.UseResponseWriter(sw.gen); !live {
				return stream.ErrStreamEnded
			}
		}
		if c.beforeSend.Load() != nil {
			if err := c.runBeforeSend(); err != nil {
				// A copy declared here: storing &err itself would move err
				// to the heap on every call, refused or not.
				refusal := err
				sw.refused.Store(&refusal)
				return err
			}
		}
		var err error
		if implicit {
			headers, declared, adds, ok := sw.contextHead(nil, true)
			if !ok {
				// The request has ended: nothing of the Context is touched.
				return sw.headRefusal()
			}
			if adds {
				err = sw.writeImplicitHead(headers, declared)
			}
		}
		// Marked used whether or not the head went out, as WriteHeader's is: the
		// response may be on the wire, and the error path must not answer it again.
		c.streamUsed.Store(true)
		return err
	}
	return nil
}

// writeImplicitHead sends the head of a response whose first call was a Write
// or Flush: status 200 and headers, the Context's response headers (what
// middleware set) as contextHead returned them, through the streamer and not
// through WriteHeader, which would come back to markUsed. declared: a HEAD
// answer that keeps the Content-Length set on the Context, the size of the body
// a GET would have; on the native HTTP/1 writer that head is not chunked, so it
// is written whole, as a Close answer is. Cold: once per streamed response that
// does not begin with WriteHeader (celeris#1770).
func (sw *StreamWriter) writeImplicitHead(headers [][2]string, declared bool) error {
	if declared {
		if ea, ok := sw.streamer.(stream.EmptyAnswerCloser); ok {
			if answered, err := ea.AnswerEmptyOnClose(sw.stream, 200, headers, false); answered {
				return err
			}
		}
	}
	if sw.use != nil {
		return sw.use.WriteHeaderUse(sw.stream, sw.gen, 200, headers)
	}
	return sw.streamer.WriteHeader(sw.stream, 200, headers)
}

// contextHead is where a streamed head reads the Context. It returns the head's
// headers: the caller's and the Context's (mergeStreamHeaders), in a slice that
// does not share the live list's array; adds is false, and they are the
// caller's alone, for a writer that adds none (taken after a Hijack, or on an
// upgraded connection; the hijacked clause is defensive: a writer and a
// hijacked connection never meet). With implicit, a HEAD keeps the
// Content-Length set on the Context, and declared reports it.
//
// The writer is claimed meanwhile (errHeadBusy), so that the release of the
// request waits for the copy before it resets the Context (endStreamWriters):
// two atomic operations, and nothing is written or waited for under the claim.
// ok is false, and nothing was read, for a writer that is not open: its request
// has ended. A goroutine that kept the writer past its handler therefore reads
// its own request's headers or nothing (celeris#1770, #1789).
//
//go:noinline
func (sw *StreamWriter) contextHead(caller [][2]string, implicit bool) (headers [][2]string, declared, adds, ok bool) {
	if !sw.refused.CompareAndSwap(nil, errHeadBusy) {
		return nil, false, false, false
	}
	c := sw.ctx
	headers = caller
	// A detached request that took the raw write function gets no implicit
	// head either (ownsConn, celeris#1768).
	if c.streamTakenOnly && !c.hijacked && !c.upgraded && (!implicit || !c.rawTaken || !c.detached) {
		adds = true
		set := c.headHeaders()
		headers = mergeStreamHeaders(set, caller)
		// The live list is cleared at the release: what goes to the engine is a
		// copy. The list Detach took is not written to.
		if c.detachSnap == nil && len(set) > 0 && len(headers) > 0 && &headers[0] == &set[0] {
			headers = slices.Clone(headers)
		}
		if implicit {
			if length, has := contextLength(set); has && headRequest(sw.stream) {
				headers = append(headers[:len(headers):len(headers)], [2]string{"content-length", length})
				declared = true
			}
		}
	}
	sw.refused.Store(nil)
	return headers, declared, adds, true
}

// headRefusal answers a head whose writer could not be claimed: the request has
// ended, or another call on the writer is under way (which is not allowed).
//
//go:noinline
func (sw *StreamWriter) headRefusal() error {
	if r := sw.refused.Load(); r != nil {
		return *r
	}
	return stream.ErrStreamEnded
}

// headHeaders are the Context's response headers as a head written through a
// StreamWriter sends them: once the request is detached, the copy Detach took,
// whose array nothing writes (the session middleware's before-send function
// replaces the list to take its cookie back); before that, or without Detach,
// the live ones.
func (c *Context) headHeaders() [][2]string {
	if s := c.detachSnap; s != nil {
		return s.headers
	}
	return c.respHeaders
}

// emptyAnswerHeadersOf is emptyAnswerHeaders for a list of headers that may not
// be a Context's own (a detached request's copy): emptyAnswerHeaders reads
// nothing else of the Context it is given. It keeps the empty answer of a
// request that is not detached as it was. Cold.
//
//go:noinline
func emptyAnswerHeadersOf(set [][2]string, head bool) [][2]string {
	src := Context{respHeaders: set}
	return emptyAnswerHeaders(&src, head)
}

// contextLength returns the first content-length among the Context's headers.
func contextLength(hs [][2]string) (string, bool) {
	for _, h := range hs {
		if len(h[0]) == len("content-length") && strings.EqualFold(h[0], "content-length") {
			return h[1], true
		}
	}
	return "", false
}

// headRequest reports whether the request on the wire is a HEAD, which decides
// whether a body is sent. Not c.method, which a method override can change.
func headRequest(s *stream.Stream) bool {
	if s.IsHEAD {
		return true
	}
	for _, h := range s.Headers {
		if h[0] == ":method" {
			return h[1] == "HEAD"
		}
	}
	return false
}

// mergeStreamHeaders returns the headers of a streamed response's head: the
// caller's, then the Context's response headers (ctxHs) that the caller did not
// give (celeris#1770, #1772). The rules:
//
//   - the caller's headers win on a name (case-insensitive): a Context header
//     whose name the caller passes is left out;
//   - set-cookie and vary are the exceptions: both are kept, and a Context
//     value is left out only when the caller passes the identical name and
//     value, so WriteHeader(code, c.ResponseHeaders()) puts each header on the
//     wire once, a session cookie is not lost behind a cookie of the caller's,
//     and a Vary: Origin of the cors middleware is not lost behind the caller's
//     Vary: Accept-Encoding;
//   - content-length and transfer-encoding never come from the Context: the
//     response is streamed (chunked on HTTP/1.1), and a chunked head that
//     declares a length is malformed (RFC 9112 section 6.2).
//
// The caller's slice is returned as it is (no copy, no allocation) when nothing
// of the Context's is added, and ctxHs itself when there are no caller headers
// and nothing of it is dropped; otherwise one fresh slice, once per stream.
// Never retained by the engines (they copy the fields out as they write them).
func mergeStreamHeaders(ctxHs, caller [][2]string) [][2]string {
	// A caller list that begins with the Context's own, pair for pair (a handler
	// that passes c.ResponseHeaders(), with or without headers appended), leaves
	// nothing to add: each Context header has its identical twin.
	if len(caller) >= len(ctxHs) && slices.Equal(ctxHs, caller[:len(ctxHs)]) {
		return caller
	}
	// One pass: each Context header is asked about once. out stays nil while
	// the answer can still be the caller's slice, or ctxHs itself.
	var out [][2]string
	drop := -1 // index of the first Context header left out
	for i, h := range ctxHs {
		if !contextHeaderAdded(h, caller) {
			if drop < 0 {
				drop = i
			}
			continue
		}
		if out == nil {
			if len(caller) == 0 && drop < 0 {
				continue
			}
			out = make([][2]string, 0, len(caller)+len(ctxHs))
			out = append(out, caller...)
			if len(caller) == 0 {
				out = append(out, ctxHs[:drop]...)
			}
		}
		out = append(out, h)
	}
	switch {
	case out != nil:
		return out
	case len(caller) > 0 || drop == 0:
		return caller // nothing of the Context's is added
	case drop < 0:
		return ctxHs // no caller headers and nothing dropped
	}
	// Only the headers in front of the first one left out are added.
	return append(make([][2]string, 0, drop), ctxHs[:drop]...)
}

// contextHeaderAdded reports whether the Context's header h goes into a merged
// head given the caller's headers (see mergeStreamHeaders).
func contextHeaderAdded(h [2]string, caller [][2]string) bool {
	name := h[0]
	if len(name) == len("content-length") && strings.EqualFold(name, "content-length") {
		return false
	}
	if len(name) == len("transfer-encoding") && strings.EqualFold(name, "transfer-encoding") {
		return false
	}
	// Both kept (unless identical) for the two headers that are lists of
	// values by nature.
	multi := (len(name) == len("set-cookie") && strings.EqualFold(name, "set-cookie")) ||
		(len(name) == len("vary") && strings.EqualFold(name, "vary"))
	for _, k := range caller {
		if len(k[0]) != len(name) || (k[0] != name && !strings.EqualFold(k[0], name)) {
			continue
		}
		if !multi || k[1] == h[1] {
			return false
		}
	}
	return true
}

// WriteHeader sends the status line and headers. Call it before the first Write
// or Flush: without it, that call sends a 200 head.
//
// WriteHeader sends the headers it is given and the response headers already
// set on the Context, such as those of the CORS middleware. On a detached
// Context those are the headers set before Detach. On a name in both,
// the given value wins, except Set-Cookie and Vary, which keep both.
// Content-Length and Transfer-Encoding are never taken from the Context, with
// one exception: a HEAD answer that begins with a Write or a Flush keeps the
// Content-Length set there. On epoll, io_uring and Adaptive over HTTP/1.1, one
// that begins with a Close does too. A status below 200 sends only the headers
// it is given. A StreamWriter taken after Hijack or UpgradeWebSocket sends no
// implicit head and adds no Context headers.
//
// After a final status has been sent, a later WriteHeader sends nothing. It
// returns nil, or an error once the response has ended.
//
// On epoll, io_uring and Adaptive over HTTP/1.1 a body is sent chunked, so a
// Content-Length given to WriteHeader is sent only with a response that has
// no body: the answer to a HEAD request, or a 304. A 1xx or 204 head never
// carries a Content-Length.
func (sw *StreamWriter) WriteHeader(status int, headers [][2]string) error {
	if r := sw.refused.Load(); r != nil {
		return sw.headerRefused(r, status, headers)
	}
	// The Context's headers join the caller's, after markUsed (the before-send
	// functions have run, and may have set some: a session cookie) and before
	// the engine is called (contextHead). Not for an interim (1xx) head, and not
	// for a writer taken after a Hijack (streamTakenOnly is false) or on a
	// connection that is upgraded (upgraded is set); one taken after a response
	// written whole is born closed and returned above. A handler that passes
	// c.ResponseHeaders() itself gets each header once.
	if status >= 200 {
		if err := sw.markUsed(); err != nil {
			return err
		}
		merged, _, _, ok := sw.contextHead(headers, false)
		if !ok {
			return sw.headRefusal()
		}
		headers = merged
	} else if status != 101 {
		return sw.interimHead(status, headers)
	} else if err := sw.markUsed(); err != nil {
		return err
	}
	if sw.use != nil {
		return sw.use.WriteHeaderUse(sw.stream, sw.gen, status, headers)
	}
	return sw.streamer.WriteHeader(sw.stream, status, headers)
}

// Write sends a chunk of the response body. May be called multiple times. On
// HTTP/1.1 an empty data sends nothing (a zero-length chunk would end the
// response). On epoll, io_uring and Adaptive a Write after the headers of a
// response that has no body (HEAD, 1xx, 204, 304) sends nothing and returns a
// nil error ([StreamWriter.BytesWritten] counts it). The std engine leaves that
// case to net/http. A Write after Close is described in [StreamWriter]. One
// Write of more than 1 GiB is sent
// as several chunks, so an error part-way leaves the first of them sent.
//
// On HTTP/2 the chunk is held to the peer's flow-control windows
// (RFC 9113 §6.9.1). Called from a worker-pool goroutine (an async route), Write
// blocks until the windows let the whole chunk go, for no longer than the
// server's WriteTimeout from the call (0 = no bound): then the stream is reset
// with INTERNAL_ERROR and Write returns an error wrapping
// [os.ErrDeadlineExceeded]. It returns the stream's context error when the
// peer resets the stream or the connection closes. Called from a handler on
// the event loop, it does not block: what the windows refuse is buffered and
// sent as the peer grants window. When Write returns an error it reports 0
// bytes written, though part of the chunk may already have been sent on
// HTTP/2, and [StreamWriter.BytesWritten] does not count it. On HTTP/1.1 on
// epoll, io_uring and Adaptive none of the chunk is staged when it returns an
// error (a Write of more than 1 GiB excepted; see [StreamWriter.Flush] for the limits that refuse one).
//
// On HTTP/2 the stream ends when the handler returns, detached or not (see
// [Context.Detach]): a Write, WriteHeader or Close from a goroutine that
// outlived the handler returns an error and sends nothing, so it can never
// reach another request's response. Finish the stream before the handler
// returns.
func (sw *StreamWriter) Write(data []byte) (int, error) {
	if r := sw.refused.Load(); r != nil {
		return sw.writeRefused(r, data)
	}
	if err := sw.markUsedImplicit(); err != nil {
		return 0, err
	}
	var err error
	if sw.use != nil {
		err = sw.use.WriteUse(sw.stream, sw.gen, data)
	} else {
		err = sw.streamer.Write(sw.stream, data)
	}
	if err != nil {
		return 0, err
	}
	sw.bytesWritten.Add(int64(len(data)))
	return len(data), nil
}

// writeRefused is the refusal arm of Write, out of line so that the open path of
// Write has the shape it has on main (the nil test falls through).
//
//go:noinline
func (sw *StreamWriter) writeRefused(r *error, data []byte) (int, error) {
	if r == errClosed {
		// After a Close that returned nil: sent nowhere, counted, as the
		// native HTTP/1 writer always did (an io.Writer must not answer
		// (0, nil) for a non-empty slice).
		sw.bytesWritten.Add(int64(len(data)))
		return len(data), nil
	}
	if late(r) {
		var n int
		var err error
		if now := sw.lateCall(r, func() { n, err = sw.Write(data) }); now != nil {
			return sw.writeRefused(now, data)
		}
		return n, err
	}
	return 0, *r
}

// BytesWritten returns the total bytes written through this StreamWriter.
// Safe for concurrent use.
func (sw *StreamWriter) BytesWritten() int64 {
	return sw.bytesWritten.Load()
}

// Unsent reports how many bytes of the response the engine has accepted from
// [StreamWriter.Write] and has not yet handed to the kernel (HTTP/2: not yet
// sent for the peer's flow-control windows). It is a read: it takes no part in
// sending and returns at once, on any goroutine and on the event loop too. It
// answers for every engine and protocol (see [StreamWriter.WaitDrain] for the
// table). A loop that polls it on the event loop thread to wait would spin that
// loop while nothing sends the bytes: wait with [StreamWriter.WaitDrain] from a
// goroutine instead.
//
// On HTTP/1.1 on epoll, io_uring and Adaptive the figure is what the 64 MiB
// limit of [ErrStreamRefused] is measured against: a writer that keeps Unsent
// well under it is never refused (before [Context.Detach] nothing is sent, so
// it can only grow: write less than the limit, or Detach). It counts a
// response still queued from earlier on the same connection, and under
// io_uring a SEND_ZC's buffer until the kernel has released it.
func (sw *StreamWriter) Unsent() int {
	// One load: the value is only tested, never used again. A closed writer
	// (errClosed) is not refused: the engine answers for its stream.
	if refuses(sw.refused.Load()) {
		return 0
	}
	if d, ok := sw.streamer.(stream.DrainStreamer); ok {
		return d.UnsentUse(sw.stream, sw.gen)
	}
	return 0
}

// abortWrite tells the engine that the stream is over, for a write that
// another goroutine is parked in, from outside it (middleware/sse, a Close
// answer, celeris#1759; ctxkit.AbortStreamWrite). It is not public API and it
// is not on the write path: nothing a Write or a Flush runs changes. The
// engine's writer does the work if it can (stream.WriteAborter: the parked
// write ends 2 s after the client's last progress, by an HTTP/2 reset with
// CANCEL or, on std, a cut of the write); a writer without it has nothing to
// abort. A writer
// whose request has ended is refused first, so a Close that arrives late
// never reaches the stream's next use. The type assertion is made at the call,
// as Unsent's is: the struct, at 80 bytes, gains nothing.
func (sw *StreamWriter) abortWrite() {
	if refuses(sw.refused.Load()) {
		return
	}
	if a, ok := sw.streamer.(stream.WriteAborter); ok {
		a.AbortWrite(sw.stream, sw.gen)
	}
}

// abortedByUs reports whether the stream's cancellation is the engine's own abort
// reset (see abortWrite), not the peer's RST_STREAM or the stall judge's verdict:
// for middleware/sse's Client.Close, which returns nil after its own abort and the
// cancellation's error otherwise (celeris#1759; ctxkit.AbortedStreamWrite). Cold,
// not public, and not on the write path. A writer whose request has ended, or
// without the information, reports false.
func (sw *StreamWriter) abortedByUs() bool {
	if refuses(sw.refused.Load()) {
		return false
	}
	if a, ok := sw.streamer.(stream.AbortResetReporter); ok {
		return a.AbortReset(sw.stream, sw.gen)
	}
	return false
}

// WaitDrain blocks the calling goroutine until [StreamWriter.Unsent] is at
// most maxUnsent, the connection ends, or ctx is done. It is how a handler
// that produces a response faster than the client reads it (an export, a
// large download, a feed) paces itself on the epoll, io_uring and Adaptive
// engines, where [StreamWriter.Write] queues and returns: write a chunk or a
// few, then WaitDrain(ctx, low) once Unsent passes a high mark. The default
// Write never waits (a Hub fan-out or a broker must not stall on one slow
// client), so a writer that never calls WaitDrain is cut at the 64 MiB limit
// of [ErrStreamRefused] as before.
//
//	for chunk := range chunks {
//		if _, err := sw.Write(chunk); err != nil {
//			return err
//		}
//		if sw.Unsent() > 8<<20 {
//			if err := sw.WaitDrain(ctx, 1<<20); err != nil {
//				return err // the client left, the response was cut, or ctx ended
//			}
//		}
//	}
//
// The same code is right on every engine and protocol; what each does is:
//
//	engine and protocol              Unsent                       WaitDrain
//	std (HTTP/1.1, HTTP/2)           0 (Write blocks in the       nil at once
//	                                 kernel itself)
//	epoll, io_uring, Adaptive,       bytes staged (nothing is     ErrWaitBeforeDetach at
//	HTTP/1.1, before Detach          sent until the handler       once
//	                                 returns)
//	same, after Detach, from a       bytes queued for the         waits (below)
//	goroutine                        kernel
//	same, after Detach, on the       bytes queued for the         ErrWaitOnLoop at once
//	event loop (an inline handler)   kernel (a read)
//	same, after Hijack               0                            ErrWaitBeforeDetach at
//	                                                              once
//	HTTP/2, route marked Async       bytes buffered for the       nil at once (Write
//	                                 peer's window, normally 0    already waited for the
//	                                                              window)
//	HTTP/2, route not Async          bytes buffered for the       ErrWaitOnLoop at once
//	                                 peer's window (the buffer
//	                                 is not capped)
//	HTTP/2, after the handler        0                            an error at once (the
//	returned                                                      stream has ended)
//
// Where WaitDrain waits (a detached HTTP/1.1 connection) it returns nil once
// Unsent is at most maxUnsent (a negative maxUnsent is 0), an error wrapping
// [net.ErrClosed] if the connection ends first (the peer left, the server shut
// down, the write timeout closed a stalled peer), [ErrStreamRefused] if the
// engine cut the response at its limit, or ctx's error. It returns nil at once
// when Unsent is already at most maxUnsent. On a detached connection called on
// an event loop it returns [ErrWaitOnLoop] at once, whether or not anything is
// unsent, so a handler that waits on the loop fails the first time it runs and
// not only under a slow client (before Detach it returns
// [ErrWaitBeforeDetach], on any thread). A handler that streams a large
// response and waits must run on a goroutine: mark the route [Route.Async]
// (it then also waits on HTTP/2) or [Context.Detach] and write from a
// goroutine (HTTP/1.1).
//
// How soon it returns: the wait looks at the connection from time to time, it is
// not woken by the engine, so that the engine's send paths carry nothing for it.
// The interval follows the drain: it estimates how fast the client takes bytes
// and sleeps about as long as the queue needs to come down to the mark, never
// less than 50 microseconds and never more than 50 milliseconds. A queue that
// reaches the mark, and a connection that ends, are noticed within that
// ceiling of 50 ms (usually within a small fraction of the time the drain
// takes); ctx ends the wait at once. Once a wait has settled at the ceiling it
// costs the engine 20 short looks a second, however slow its client is; each
// wait starts with a few quick looks (about ten in its first 100 milliseconds)
// before it has seen the client drain.
//
// A wait is ended by the connection and by ctx, nothing else. The server's
// WriteTimeout (60 s unless set) closes a detached connection whose peer takes
// nothing for that long, which ends the wait. With WriteTimeout -1 that check
// is off, and a peer that stays connected and never reads holds the goroutine
// until the connection ends (the peer closes it, or the server shuts down) or
// ctx is done. Pass a ctx with a deadline, or keep a WriteTimeout, for any wait
// on a client you do not control. A sleeping wait holds no lock of the
// connection: the engine keeps sending to the client and other connections are
// not affected.
//
// A connection that never calls WaitDrain pays nothing for it: nothing is
// allocated for it, and no engine path does anything on its account. Calls on
// one StreamWriter must not be concurrent, as for its other methods.
func (sw *StreamWriter) WaitDrain(ctx context.Context, maxUnsent int) error {
	// One load, and the error returned is the one that load saw: a second
	// load could see another refusal stored in between. A closed writer
	// (errClosed) is not refused: the engine answers for its stream.
	if r := sw.refused.Load(); refuses(r) {
		return *r
	}
	if d, ok := sw.streamer.(stream.DrainStreamer); ok {
		return d.WaitDrainUse(ctx, sw.stream, sw.gen, maxUnsent)
	}
	return nil
}

// Flush asks the engine to send buffered data to the network. It is a request,
// not a guarantee, and on HTTP/1.1 on epoll, io_uring and Adaptive (the Linux
// default, which runs on the first two) it sends nothing: what reaches the
// peer, and when, is decided by [StreamWriter.Write]. Until
// [Context.Detach] those engines only append each Write to the connection's
// send buffer, which goes out when the handler returns, so every byte
// written so far stays in memory until then, however often Flush is called.
// That buffer is bounded at 64 MiB: a Write (or Close) that would take the
// response held unsent past it stages nothing and returns [ErrStreamRefused]
// with a count of 0, as does every later Write, Flush and Close of the
// response. The
// response is cut, and the connection is closed once the bytes staged before
// the refused Write have gone out, so the client sees a chunked body that
// never ends. A response that needs more than that has to Detach. After Detach
// each Write is handed to the connection at once (the calling goroutine
// usually tries the send, and the engine finishes what the socket does not
// take). Flush does not wait for the client: to pace a writer against a slow
// client, see [StreamWriter.Unsent] and [StreamWriter.WaitDrain]. The std
// engine flushes through [net/http.Flusher]. To deliver bytes
// while the handler is still running, Detach it (see
// [Context.EngineSupportsAsyncDetach]).
//
// On those engines Write and Close report a connection the engine has torn
// down, as net/http does: after the peer has gone away they return an error
// wrapping [net.ErrClosed]. Before Detach, Flush returns only the error that an
// earlier WriteHeader, Write or Close already returned, such as
// [ErrStreamRefused] or the close that call reported. It does not ask the
// engine, so a close made since that call is reported by the next Write or
// Close. Only a handler that runs off the engine's thread, as on an Async
// route, can see the difference. After Detach, Flush reports it too. The engine learns of the close on
// its own thread, so a Write issued at the moment the peer resets can still
// return nil, and one made before Detach by a handler that blocks the engine's
// thread cannot see it at all. A detached connection whose peer stopped reading is closed
// once more than 64 MiB are unsent: the Write that finds them over the limit
// is dropped and returns [ErrStreamRefused] (not an error wrapping
// [net.ErrClosed]), and so does each one after it. The Write before it, which
// took them over, was staged and counted, so a detached connection holds at most 64 MiB plus one
// chunk. The behavior above is HTTP/1.1's; Flush is not a delivery guarantee
// on HTTP/2 either.
func (sw *StreamWriter) Flush() error {
	if r := sw.refused.Load(); r != nil {
		return sw.flushRefused(r)
	}
	if err := sw.markUsedImplicit(); err != nil {
		return err
	}
	return sw.streamer.Flush(sw.stream)
}

// Close signals end of the response body and syncs the byte count back to
// the owning Context so that [Context.BytesWritten] reflects the total.
//
// After Detach, Close can return an error that wraps [net.ErrClosed] although
// the response arrived whole. A client may close the connection as soon as it
// has read the end of the response.
func (sw *StreamWriter) Close() error {
	// Before refused: the release resets this after it has refused the writer.
	if sw.ctx.endByDone.Load() {
		return sw.closeAfterDone()
	}
	if r := sw.refused.Load(); r != nil {
		return sw.closeRefused(r)
	}
	// A Close after only interim heads sends the final one first.
	if err := sw.markUsedClose(); err != nil {
		return err
	}
	// The writer is claimed while the end is written (errClosing), so that the
	// completion done starts waits for this Close instead of writing beside it.
	// The release does not wait: it takes the writer as it is.
	if !sw.refused.CompareAndSwap(nil, errClosing) {
		return sw.closeAfterDone()
	}
	// Again under the claim: done may have been called since the test above.
	if sw.ctx.endByDone.Load() {
		// The end's refusal, not nil: it found this claim and left it to us.
		sw.refused.CompareAndSwap(errClosing, errDone)
		return nil
	}
	var err error
	if sw.use != nil {
		err = sw.use.CloseUse(sw.stream, sw.gen)
	} else {
		// A writer that has written bytes has begun its response (the common Close:
		// an SSE stream, a chunked body): one load and no question to the adapter.
		// Only a writer with nothing written asks whether the response is still to
		// be answered (celeris#1766).
		done := false
		if sw.bytesWritten.Load() == 0 {
			done, err = sw.ctx.answerEmpty(sw, false)
		}
		if !done {
			err = sw.streamer.Close(sw.stream)
		}
	}
	if err != nil {
		sw.unclaimFailedClose()
		return err
	}
	// Nothing to do if the release has taken the writer meanwhile.
	sw.refused.CompareAndSwap(errClosing, errClosed)
	if c := sw.ctx; c.headBesideRelease() != sw || sw.prev != nil {
		// Not the request's only writer (nearly every streamed response).
		c.closeWriters(sw)
	}
	return nil
}

// unclaimFailedClose gives up the claim of a Close that failed: only a Close
// that succeeded ends the response for the calls after it. A detached request
// whose end was reached while the Close ran found the claim and left it, so
// where the completion writes that end (native HTTP/1, endByDone) the refusal
// is stored here. Cold.
//
//go:noinline
func (sw *StreamWriter) unclaimFailedClose() {
	var to *error
	if sw.ctx.endByDone.Load() {
		to = errDone
	}
	sw.refused.CompareAndSwap(errClosing, to)
}

// flushRefused is Flush on a writer that holds a refusal. Cold.
//
//go:noinline
func (sw *StreamWriter) flushRefused(r *error) error {
	if late(r) {
		var err error
		if now := sw.lateCall(r, func() { err = sw.Flush() }); now != nil {
			return sw.flushRefused(now)
		}
		return err
	}
	return refusedAnswer(r)
}

// closeAfterDone is a Close that writes nothing and touches nothing of the
// response: one that comes after done on a response done ends (native HTTP/1,
// Context.endByDone), which done's completion may be ending on another
// goroutine, or one that lost the writer to the completion, to the release or to
// another call. A refusal answers as ever. Out of line (cold).
//
//go:noinline
func (sw *StreamWriter) closeAfterDone() error {
	if r := sw.refused.Load(); r != nil {
		return sw.closeRefused(r)
	}
	return nil
}

// closeRefused is Close on a writer that holds a refusal: that of a detached
// request's end (errDone, a writer still open; errDoneClosed, one a Close had
// ended), a lateRefusal, or any other, which is answered as ever. Cold.
//
//go:noinline
func (sw *StreamWriter) closeRefused(r *error) error {
	switch r {
	case errDone:
		return sw.closeRefusedByDone()
	case errDoneClosed:
		return nil
	}
	if late(r) {
		var err error
		if now := sw.lateCall(r, func() { err = sw.Close() }); now != nil {
			return sw.closeRefused(now)
		}
		return err
	}
	return refusedAnswer(r)
}

// closeRefusedByDone is Close on a writer that the end of a detached request
// has stopped and that is still open. On native HTTP/1 the completion writes
// the end (endByDone) and there is nothing to do; on std and HTTP/2 nothing of
// done's ends the response, so Close ends it as it always does, and leaves
// writes refused. Cold.
//
//go:noinline
func (sw *StreamWriter) closeRefusedByDone() error {
	if sw.ctx.endByDone.Load() {
		return nil
	}
	if err := sw.markUsed(); err != nil {
		return err
	}
	if !sw.refused.CompareAndSwap(errDone, errClosing) {
		return sw.closeAfterDone()
	}
	// Again under the claim, as in Close.
	if sw.ctx.endByDone.Load() {
		sw.refused.CompareAndSwap(errClosing, errDone)
		return nil
	}
	var err error
	if sw.use != nil {
		err = sw.use.CloseUse(sw.stream, sw.gen)
	} else {
		err = sw.streamer.Close(sw.stream)
	}
	if err != nil {
		sw.refused.CompareAndSwap(errClosing, errDone)
		return err
	}
	sw.refused.CompareAndSwap(errClosing, errDoneClosed)
	if c := sw.ctx; c.headBesideRelease() != sw || sw.prev != nil {
		c.closeWriters(sw)
	}
	return nil
}

// refusedAnswer is what Flush and Close answer for a refusal: nil for a closed
// writer (errClosed), the refusal itself for any other. Out of line (cold).
//
//go:noinline
func refusedAnswer(r *error) error {
	if r == errClosed || r == errClosing {
		return nil
	}
	return *r
}

// headBesideRelease and clearStreamWriter are the accesses of
// Context.streamWriter that a Close and the release can make at once: see the
// field. Every other access is plain, the take's above all.
func (c *Context) headBesideRelease() *StreamWriter {
	return (*StreamWriter)(atomic.LoadPointer((*unsafe.Pointer)(unsafe.Pointer(&c.streamWriter))))
}

func (c *Context) clearStreamWriter() {
	atomic.StorePointer((*unsafe.Pointer)(unsafe.Pointer(&c.streamWriter)), nil)
}

// closeWriters is what a Close that returned nil does (celeris#1766) when sw is
// not the request's only writer (the only writer, nearly every streamed response,
// is closed inline by [StreamWriter.Close]): sw, and every other writer of the
// request, answer from now on as a closed writer. The others are found by walking the chain from the Context's head, and only
// if sw is in it: a late Close, from a goroutine that kept the writer, after
// the Context was released and reused, finds the next request's chain without
// sw and refuses none of it (sw itself holds errStreamEnded by then, and
// returned before reaching here; the walk is the second line). Each store is a
// CompareAndSwap from nil: a refusal already there (a before-send function's, or
// the request's end) stays. Cold: off the Write path; calls on the writers of one request are not concurrent (see
// [StreamWriter]).
//
// The head is loaded once, by whichever goroutine closes. In the supported
// orders that load is ordered after the take (Detach, or the take itself, happens
// before the goroutine that uses the writer starts), and before the release (this
// Close happens before done, and the waiter reads detachDone before it releases
// the Context). It is atomic (headBesideRelease) for the one misuse where it runs
// beside the release, a handler that returned without Detach: it finds the chain
// or nil, and the CompareAndSwap from nil keeps either harmless. A Close
// concurrent with another take or Close of the same request is the documented
// misuse, which -race reports: the take is plain (celeris#1575).
//
//go:noinline
func (c *Context) closeWriters(sw *StreamWriter) {
	// A load first: the locked store only for a writer that holds nothing yet.
	if sw.refused.Load() == nil {
		sw.refused.CompareAndSwap(nil, errClosed)
	}
	head := c.headBesideRelease()
	if head == sw && sw.prev == nil {
		// The request's only writer: nothing to walk and nothing else to refuse.
		// Close closes this case itself and does not call here for it.
		return
	}
	c.closeWritersWalk(sw, head)
}

// closeWritersWalk is the walk of closeWriters for a chain of more than one
// writer: if sw is in the chain that starts at head, every writer of it is
// refused (each store a load first, then a CompareAndSwap from nil). For a chain
// of the one writer sw it does what closeWriters' early return does (the tests
// call it on such a chain and compare).
func (c *Context) closeWritersWalk(sw, head *StreamWriter) {
	for w := head; w != nil; w = w.prev {
		if w != sw {
			continue
		}
		for o := head; o != nil; o = o.prev {
			if r := o.refused.Load(); r == nil || late(r) {
				o.refused.CompareAndSwap(r, errClosed)
			}
		}
		return
	}
}

// answerEmpty is the native HTTP/1 answer to a response that never began, asked
// by a Close before any WriteHeader, by the done of a detached request, and by
// the handler's return for a writer that sent nothing (celeris#1766): the answer
// the handler-return path gives a handler that sent nothing (HandleStream: status
// 200 and emptyAnswerHeaders, so the headers middleware set, and for a HEAD the
// size the handler declared), written by the writer's AnswerEmptyOnClose. It does
// nothing, and the caller goes on the ordinary way, when:
//
//   - the writer is not the native HTTP/1 one (HTTP/2's processor and net/http
//     answer at the handler's return; they have no EmptyAnswerCloser);
//   - the response was written before the writer was taken (c.String and the
//     like: streamTakenOnly is set at the take only when nothing was written yet),
//     whose own bytes are the whole response and which a Close has nothing to end;
//   - the response has begun (the adapter's AnswerPending says not);
//   - the connection was upgraded (UpgradeWebSocket) and is detached: it is
//     the WebSocket's (celeris#1770).
//
// The order of the work is the cost: the interface assertion, a plain load of
// streamTakenOnly, then the writer's own cheap AnswerPending; only a response
// that has not begun goes on to read the Context's headers (headHeaders, c.method)
// and build the answer. So the common Close (an SSE or chunked response that
// began) costs one type assertion, one load and one call that reads two fields,
// and touches no field of the Context a goroutine could race with (c.detached,
// c.respHeaders). force is true for the done path, whose connection is closing by
// definition; a writer on the detached side of its connection says so itself, so
// the Close path never reads c.detached.
//
// The status is recorded (c.statusCode = 200, for the logger and the
// metrics) only on the handler's own goroutine: a detached request's
// goroutine does not write Context fields the handler goroutine's middleware
// reads after Next (the done path records the 200 in the done snapshot
// instead; a detached Close records nothing, and the field's default is
// 200). The take has already made the response count as written (isWritten).
// Cold.
//
// The stream comes from the writer: the object c.stream holds for as long as
// the request lasts, and a field nothing writes after the take. What is left
// of the Context here (c.streamTakenOnly, c.method, c.detachSnap,
// c.respHeaders, c.statusCode) is plain, and one misuse reaches it beside the
// release: a handler that returns without Detach while a goroutine of its is
// inside a Close with nothing written. -race reports that, and the adapter's
// own fields with it. Such a Close, once past its test of refused, is not
// tested again: if it stalls until the connection serves its next request, it
// can write an empty answer into that request's response, ahead of its head
// or behind a response already written whole, and that answer then carries
// the headers of that next request. Keeping it out would take a lock shared
// with the release.
//
//go:noinline
func (c *Context) answerEmpty(sw *StreamWriter, force bool) (bool, error) {
	ea, ok := sw.streamer.(stream.EmptyAnswerCloser)
	if !ok || !c.streamTakenOnly {
		return false, nil
	}
	pending, detached := ea.AnswerPending()
	// An upgraded connection that was detached is the WebSocket's: no HTTP
	// answer goes on it (celeris#1770). Without Detach no 101 can have been
	// written, and the client gets the ordinary answer.
	if !pending || ((force || detached) && c.ownsConn()) {
		return false, nil
	}
	done, err := ea.AnswerEmptyOnClose(sw.stream, 200, emptyAnswerHeadersOf(c.headHeaders(), headRequest(sw.stream)), force || detached)
	if done && !force && !detached {
		c.statusCode = 200
	}
	return done, err
}

// handlerReturned is the return's half of the end of a detached request
// (detachSnapshot): the handler has returned, and if done has been called the
// response ends now. Run before the goroutine that waits for done. Out of
// line: only a detached request comes here.
//
//go:noinline
func (c *Context) handlerReturned() {
	snap := c.detachSnap
	if snap == nil {
		return
	}
	snap.returned.Store(true)
	// The lock is taken by a call still running (lateCall): then the
	// completion, which waits for it, stops the writers. The handler's
	// goroutine never waits.
	if snap.doneCalled.Load() && snap.mu.TryLock() {
		c.endDetached(c.detachDone)
		snap.mu.Unlock()
	}
}

// lateRefusal is what a writer holds between done and the handler's return on
// native HTTP/1, where the completion writes the end of the response from a
// goroutine of its own: not a refusal of anything, but the sign that a call
// goes through lateCall. It costs a call on an open writer nothing: the writer
// already looks for a refusal.
type lateRefusal struct{ snap *detachSnapshot }

func (lateRefusal) Error() string { return "celeris: done was called" }

func late(r *error) bool {
	if r == nil {
		return false
	}
	_, ok := (*r).(lateRefusal)
	return ok
}

// guardWriters stores a lateRefusal in the open writers of a request whose
// handler was still running at done: the ones whose end the completion writes.
//
//go:noinline
func (c *Context) guardWriters(snap *detachSnapshot) {
	if !c.streamTakenOnly || c.hijacked || c.ownsConn() || c.streamWriter == nil {
		return
	}
	if _, ends := c.streamWriter.streamer.(stream.DoneCompleter); !ends {
		return
	}
	snap.late = lateRefusal{snap}
	for sw := c.streamWriter; sw != nil; sw = sw.prev {
		sw.refused.CompareAndSwap(nil, &snap.late)
	}
}

// lateCall runs call, a method of a writer that holds a lateRefusal, as on an
// open writer, under the lock the end of the response waits for. Once the
// handler has returned it runs nothing and stops the writers itself. It
// returns nil when call ran, else the refusal the writer holds.
//
//go:noinline
func (sw *StreamWriter) lateCall(r *error, call func()) *error {
	snap := (*r).(lateRefusal).snap
	snap.mu.Lock()
	defer snap.mu.Unlock()
	if now := sw.refused.Load(); now != r {
		return now
	}
	// r is still there, so the response has not been ended: the Context is this
	// request's.
	if snap.returned.Load() {
		c := sw.ctx
		c.endDetached(c.detachDone)
		return sw.refused.Load()
	}
	sw.refused.CompareAndSwap(r, nil)
	// Back, unless call closed the writer or a before-send function refused it.
	defer sw.refused.CompareAndSwap(nil, r)
	call()
	return nil
}

// endDetached stops the writers of a detached request whose response has ended:
// done was called and the handler has returned. Both sides may find that, so it
// is safe to run twice, at once.
//
//go:noinline
func (c *Context) endDetached(ch chan struct{}) {
	c.markEndByDone(ch)
	c.refuseAtDone(ch)
}

// markEndByDone records, on a response the completion ends (the native HTTP/1
// writer), that the end is the completion's to write: a later Close does
// nothing, so that the two cannot both write it.
//
//go:noinline
func (c *Context) markEndByDone(ch chan struct{}) {
	if c.detachDone != ch || !c.streamTakenOnly || c.hijacked || c.ownsConn() {
		return
	}
	if sw := c.streamWriter; sw != nil {
		if _, ends := sw.streamer.(stream.DoneCompleter); ends {
			c.endByDone.Store(true)
		}
	}
}

// refuseAtDone is the refusal of the request's writers at the end of a detached
// request (celeris#1770): every Write, Flush and WriteHeader from now on answers
// ErrStreamEnded and sends nothing, so what a goroutine writes after done, the
// handler gone, fails every time, not only once the Context is released.
// errDone leaves an open writer open for the completion and for a Close;
// errDoneClosed marks one that a Close had ended. A head being copied out of the Context is waited for (a copy in
// memory); any other state stays. Not by a second done that finds the Context
// serving another request (detachDone).
//
//go:noinline
func (c *Context) refuseAtDone(ch chan struct{}) {
	if c.detachDone != ch {
		return
	}
	for sw := c.streamWriter; sw != nil; sw = sw.prev {
		for {
			r := sw.refused.Load()
			if r == errHeadBusy {
				runtime.Gosched()
				continue
			}
			to := errDone
			if r == errClosed {
				to = errDoneClosed
			} else if r != nil && !late(r) {
				break
			}
			if sw.refused.CompareAndSwap(r, to) {
				break
			}
		}
	}
}

// answerOnDone is the done function's part (celeris#1766): a detached native
// HTTP/1 request whose StreamWriter was taken and never began a response is
// answered once, with the empty 200 and Connection: close, because nothing else
// answers it (the handler's return does not, for a detached Context) and its
// client would wait for ever. It reports whether it answered, for the done
// snapshot to record the 200. Only for a request that took a StreamWriter
// (streamTakenOnly): a detached handler that wrote its own bytes without a writer
// (the WebSocket upgrade) has answered for itself. ch is the channel this done
// closes: a second done (a misuse that panics at the close) finds it closed and
// does nothing, and one that comes after the Context was released, and maybe
// taken by another request, finds another detachDone or a released stream, and
// does nothing: the answer is never written into a connection that is not this
// request's.
//
//go:noinline
func (c *Context) answerOnDone(ch chan struct{}) bool {
	select {
	case <-ch:
		return false
	default:
	}
	if c.detachDone != ch || c.released() || !c.streamTakenOnly || c.hijacked {
		return false
	}
	// A failed request's answer is completeDetached's (answerFailureOnDone),
	// and so is that of a done that ran before the handler returned (its
	// deferred call in a panic): whether it failed is not known yet. fail is
	// read only once returned is seen, which orders the handler's writes.
	if snap := c.detachSnap; snap != nil && (!snap.returned.Load() || snap.fail != nil) {
		return false
	}
	// After interim heads only, the final answer is completeDetached's, which
	// knows whether the handler failed.
	if c.interimOnly.Load() && !c.streamUsed.Load() {
		return false
	}
	sw := c.streamWriter
	if sw == nil || sw.refused.Load() != nil {
		return false
	}
	done, _ := c.answerEmpty(sw, true)
	return done
}

// completeDetached ends a detached request's response that began and was not
// closed, once its handler has returned and done was called (celeris#1770): done
// is the return of a detached handler, and a handler that returns without an
// error completes its response, as HandleStream's return does for a handler that
// is not detached. It runs on the goroutine that waits for done, before the
// Context's release. Only the native HTTP/1 writer leaves a response open:
// net/http and the HTTP/2 processor end it when the handler returns, detached or
// not. A response that is cut (a failed write, a body that is not as long as
// declared, a handler that returned an error or panicked, a done that ran in a
// panic) is not ended: the connection is closed instead, so that a cut body is
// never taken for a whole one, once the bytes accepted before the cut have been
// sent. Nothing is done for an upgraded or hijacked connection, or a writer that
// a Close or a refusal ended. A Close that comes after both does nothing
// (Context.endByDone), so this is the only writer of the end then.
//
//go:noinline
func (c *Context) completeDetached() {
	// Both have happened. A call running on a writer is waited for (lateCall),
	// and the writers are stopped if the return could not.
	if snap := c.detachSnap; snap != nil {
		snap.mu.Lock()
		c.endDetached(c.detachDone)
		snap.mu.Unlock()
		// The error answer of a failed request, before anything below ends the
		// response with the empty 200.
		if snap.fail != nil {
			c.answerFailureOnDone(snap.fail)
		}
	}
	if !c.streamTakenOnly || c.hijacked || c.ownsConn() {
		return
	}
	sw := c.streamWriter
	if sw == nil {
		return
	}
	dc, ok := sw.streamer.(stream.DoneCompleter)
	if !ok {
		return
	}
	// A Close already running when done was called ends the response itself:
	// wait for it. It hands bytes to the engine and waits for nothing of the
	// client's.
	for sw.refused.Load() == errClosing {
		runtime.Gosched()
	}
	// errDone is an open writer: this completion ends its response.
	if r := sw.refused.Load(); r != nil && r != errDone {
		return
	}
	// done skips the empty answer while a Close holds the writer, and that
	// Close, finding done called, writes nothing: answer it here.
	// A failed handler that sent only interim heads is not answered: its
	// response is cut (CompleteDetached).
	if sw.bytesWritten.Load() == 0 && (!c.handlerFailed && !c.donePanicked || !c.interimOnly.Load()) {
		if answered, _ := c.answerEmpty(sw, true); answered && c.detachSnap != nil {
			// What the collector records; read after this, on this goroutine.
			c.detachSnap.status = 200
		}
	}
	// Not an expired idle deadline: that gives what is still queued one second,
	// and a client that reads later than that loses the rest of the bytes the
	// server accepted (the shutdown's gate ends a stream in this way).
	if !dc.CompleteDetached(c.stream, c.handlerFailed || c.donePanicked) {
		c.stream.CloseWhenSent()
	}
	// The response has its end: every writer of the request is closed, so a
	// Close from now on writes nothing, whatever the release resets meanwhile.
	c.closeWriters(sw)
}

// answerFailureOnDone gives a detached native HTTP/1 request whose handler
// returned an error or panicked the default error answer, if no final response
// was sent by the time done was called and the handler had returned. A failure
// behind interim heads only is a plain 500, as without Detach. A writer closed
// with nothing sent has answered already (the adapter says the response has
// begun). It runs on the goroutine that waits for done. Cold.
//
//go:noinline
func (c *Context) answerFailureOnDone(f *detachFailure) {
	// Not on a connection the request hijacked or took for itself, and not
	// behind a response written whole before Detach.
	if !c.detachNative || c.hijacked || c.ownsConn() || c.written && !c.streamTakenOnly {
		return
	}
	fa, ok := c.stream.ResponseWriter.(stream.FailureAnswerer)
	if !ok {
		return
	}
	if sw := c.streamWriter; sw == nil {
		// As closeDetached: not the body count of an earlier response.
		fa.ResponseTaken()
	} else {
		// A Close running when done was called answers itself.
		for sw.refused.Load() == errClosing {
			runtime.Gosched()
		}
	}
	code, msg, hdrs := f.code, f.msg, [][2]string(nil)
	if c.finalHeadOwed() {
		code, msg = 500, "Internal Server Error"
		hdrs = [][2]string{{"content-type", "text/plain; charset=utf-8"}}
	} else {
		hdrs = c.detachedErrorHeaders()
	}
	if fa.AnswerFailureOnDone(code, hdrs, []byte(msg)) {
		f.sent = code
	}
}

// closeDetached ends the connection of a detached native HTTP/1 request that is
// over, done called and its handler returned (celeris#1768): the request is the
// last on its connection, so the engine closes it once the queued bytes have
// gone. A request that put nothing on the wire is answered first with the empty
// 200 and Connection: close, as net/http and HTTP/2 answer it at the handler's
// return; the request's recorded status stays the one done saw, as on those.
// A connection the request hijacked or
// took for itself (ownsConn) is left alone: no HTTP byte of the server's and no
// close go on it. It runs on the goroutine that waits for done, after
// completeDetached and before the Context's release, so done does nothing for
// it. Cold.
//
//go:noinline
func (c *Context) closeDetached() {
	if !c.detachNative || c.hijacked || c.ownsConn() {
		return
	}
	s := c.stream
	if !c.isWritten() {
		if ea, ok := s.ResponseWriter.(stream.EmptyAnswerCloser); ok {
			// Forget the body count of the connection's earlier response, as a
			// request's first take of a StreamWriter does.
			ea.ResponseTaken()
			// The headers set before Detach, as every head of a detached
			// request reads them (headHeaders).
			_, _ = ea.AnswerEmptyOnClose(s, 200, emptyAnswerHeadersOf(c.headHeaders(), headRequest(s)), true)
		}
	}
	s.CloseWhenSent()
}

// answerUnbegunWriter is the handler's return for a request whose StreamWriter
// was taken and wrote no bytes. On a native HTTP/1 request the writer may have
// been used only in ways that put nothing on the wire (a Flush on an upgraded
// connection that was not detached): the response has not begun, so it is
// answered with the empty 200 like a handler that sent nothing, as the writer's
// own state says (celeris#1766). A response that began is ended as before, one
// written whole before the take is not answered twice, and a Close that answered
// or a writer a before-send function refused holds a refusal and is skipped. On
// std and HTTP/2 a Close before any head sends nothing, so such a request is
// answered by answerAtReturn (celeris#1788), which does nothing once a head went
// out. Cold; HandleStream calls it only for a Context whose writer was taken on
// an unwritten response.
//
//go:noinline
func (c *Context) answerUnbegunWriter(sw *StreamWriter) {
	if c.hijacked {
		return
	}
	if sw.refused.Load() == nil {
		_, _ = c.answerEmpty(sw, false)
	}
	c.answerAtReturn(c.stream)
}

// chainClosed reports whether a writer in the chain that ends at sw holds
// errClosed: a Close that returned nil on any writer of the request ends it for
// the writers taken afterwards.
func chainClosed(sw *StreamWriter) bool {
	for ; sw != nil; sw = sw.prev {
		if sw.refused.Load() == errClosed {
			return true
		}
	}
	return false
}

// StreamWriter returns a [StreamWriter] for incremental response writing.
// Returns nil if the engine does not support streaming or if buffering is
// active (see below).
//
// StreamWriter is incompatible with [Context.BufferResponse] -- if buffering
// is active, StreamWriter returns nil. Streaming writes data incrementally
// to the wire, which cannot be deferred or replayed by a buffer layer.
// [Context.CaptureResponse] does not capture streamed bytes.
// [Context.IsWritten] returns true and [Context.BytesWritten] tracks bytes
// after StreamWriter is used.
//
// Taking the StreamWriter commits nothing by itself. An error the handler
// returns, or a panic, before anything has been sent through it (no
// WriteHeader, Write, Flush or Close yet) is still answered as if the writer
// had never been taken: the error handler or the default error response
// writes it (celeris#835). This is what lets a handler such as sse.New take
// the writer, then reject the request (authentication in OnConnect) with a
// proper status. Once the writer has been used, the response belongs to the
// stream and an error is not written. On a detached Context with nothing
// sent, the error is answered when the response ends.
// A handler that takes the writer, sends nothing and returns nil is answered
// with an empty 200, as a handler that answers nothing is. So is one that
// sent only an interim (1xx) head. A handler that fails after only an
// interim head is answered 500. On HTTP/2 under epoll, io_uring and Adaptive
// its stream is reset instead.
//
// On native engines (epoll, io_uring), the caller must call [Context.Detach]
// before spawning a goroutine that uses the StreamWriter. Call Close() when done.
// On HTTP/2 that goroutine must finish the stream before the handler returns
// (join it, as the sse middleware does): the stream ends with the handler,
// detached or not, and a StreamWriter call after that returns an error and
// sends nothing. That holds for a writer taken before the handler returned and
// for one the detached goroutine takes with this method afterwards: the
// Context remembers the stream's use as of [Context.Detach], and the writer it
// returns for an ended use is a non-nil writer whose calls all return an
// error. On HTTP/1 the stream lives until the detached goroutine is done.
//
// On HTTP/2 a handler that returns without calling Close does not leave the
// client waiting, as net/http does not either: on the native engines the
// stream is ended with END_STREAM when the response is complete (the headers
// are sent and, for a declared content-length, exactly that many bytes were written;
// with none declared it is complete whatever was written) and reset with
// RST_STREAM (INTERNAL_ERROR) when it is not: a body not as long as its declared
// content-length (short of it or over it, or a content-length that is not a
// plain number), or a handler that panicked, returned an error or called
// runtime.Goexit after its headers went out. END_STREAM is never sent for a
// body that is not as long as its declared length. The reset is logged through
// [Config].Logger, and the end of an unclosed complete response at Debug level.
//
// On HTTP/1.1 a handler that returns without calling Close does not leave the
// client waiting either: the chunked response is ended with its last chunk
// when the handler returns, on every engine (a HEAD response, and one with a
// status that has no content, 1xx, 204 and 304, has none to send). A response
// that declared a content-length is ended only if the handler wrote exactly
// that many bytes. A handler that panicked or returned an error after its
// headers went out, or wrote a body that is not as long as it declared, has
// not finished a response, so the last chunk is not sent: the connection is
// closed without it, on every engine, and the client sees a truncated body
// (the HTTP/1.1 form of the reset above). On std over HTTP/1.1 two clients
// cannot tell: one that has received all of a declared Content-Length, and an
// HTTP/1.0 client when no length was declared. An explicit Close ends the
// response whatever was written. Over HTTP/1.1 on epoll, io_uring and
// Adaptive, a Context that was detached before the handler returned is the
// goroutine's to end: without a Close, the engine ends the response once the
// handler has returned without an error and done has been called. On std and
// over HTTP/2 the response ends when the handler returns. On epoll, io_uring
// and Adaptive over HTTP/1.1, done answers a detached request whose
// StreamWriter has sent nothing with an empty 200 and Connection: close,
// unless the handler failed. A
// response that was refused, hijacked or already written is left as it is.
func (c *Context) StreamWriter() *StreamWriter {
	if keptContextCheck {
		c.panicIfKept("StreamWriter")
	}
	// Streaming is fundamentally incompatible with response buffering:
	// buffered responses are held in memory for possible mutation/discard,
	// but streamed bytes go directly to the wire and cannot be recalled.
	if c.bufferDepth > 0 {
		return nil
	}
	// A writer whose first use was refused (ctxkit.BeforeSend) is still the
	// response's writer, and stays refused: asking again hands it back, so
	// a second writer cannot send what the first was refused.
	// (A writer that a Close ended, errClosed, is not handed back: the take gets
	// a writer of its own, born closed, below, celeris#1766.)
	head := c.streamWriter
	if head != nil {
		if held(head.refused.Load()) {
			return head
		}
	}
	if c.released() {
		// A Context used after it was released (done() was called, or a
		// handler kept a Context it never detached). Not a streaming engine's
		// answer (nil): a refusal, so a goroutine that writes through it gets
		// an error rather than a nil pointer.
		return endedStreamWriter(c)
	}
	var rw stream.ResponseWriter
	var gen uint64
	if !c.detached {
		rw, gen = c.stream.ResponseWriter, c.stream.Gen()
		// std: guard the writer against a call after the handler returned.
		if n, ok := rw.(stream.TakeNotifier); ok {
			n.StreamTaken()
		}
	} else {
		// A detached Context's goroutine may call this after the handler
		// returned, when on HTTP/2 the stream has ended and the pooled object
		// may serve another request. Read the writer only if the stream is
		// still the use this Context was detached from; the read is ordered
		// against the release's reset, so it cannot see the next use's.
		var live bool
		if rw, live = c.stream.UseResponseWriter(c.detachGen); !live {
			if head != nil && chainClosed(head) {
				// The request's writers are closed and its use has ended: the take
				// answers as they do until the request ends (done), then as an ended
				// request's (celeris#1766). Linked, so that the end reaches it.
				return closedStreamWriter(c, head)
			}
			return endedStreamWriter(c)
		}
		gen = c.detachGen
	}
	s, ok := rw.(stream.Streamer)
	if !ok {
		return nil
	}
	if head == nil {
		// The request's first writer: the native HTTP/1 writer forgets the body
		// count of the response it served before (celeris#1766). Not for a second
		// take: a bare chunk staged by the first writer stays counted.
		if ea, ok := s.(stream.EmptyAnswerCloser); ok {
			ea.ResponseTaken()
		}
	}
	// A response that was written whole before this take (c.String, c.JSON, the
	// WriteResponse path) is over: the writer is born closed, as one taken after a
	// Close is (celeris#1766). Read before the take marks the response written;
	// a second take on a request whose first take found nothing written has
	// streamTakenOnly set and is not this.
	wholeBefore := c.written && !c.streamTakenOnly && !c.hijacked
	if !c.written {
		// Nothing was written before the writer was taken: an error before
		// its first use is still answered (reclaimUnusedStreamWriter).
		c.streamTakenOnly = true
	}
	// reset clears streamWriter, streamTakenOnly and streamUsed only on the
	// extended path. Without this a StreamWriter used without Detach stayed
	// on the pooled Context, and the next request on it reported its bytes
	// as its own (BytesWritten).
	//
	// On a detached Context neither is stored: its handler's goroutine may
	// still be reading c.written (Next, after the handler returned), and
	// Detach set extended already. That the response is written is then read
	// from the published writer (isWritten).
	if !c.detached {
		c.extended = true
		c.written = true
	}
	sw := &StreamWriter{streamer: s, stream: c.stream, ctx: c, prev: head}
	if u, ok := s.(stream.UseStreamer); ok {
		sw.use, sw.gen = u, gen
	}
	// Born closed: an earlier writer of this request was closed (a Close that
	// returned nil), the head or one below it (celeris#1766). Stored before the
	// writer is published; the writer is linked as the new head, so the request's
	// end reaches it.
	if wholeBefore || (head != nil && chainClosed(head)) {
		sw.refused.Store(errClosed)
	}
	c.streamWriter = sw
	if c.detached {
		c.publishWriter(sw)
	}
	return sw
}

// closedStreamWriter is a writer with no engine, born closed (errClosed), linked
// as the Context's head: what a take gets when the request's writers are closed
// and the stream's use has ended (a detached Context between the handler's return
// and done). Its Write, Flush and Close answer nil, its WriteHeader
// ErrStreamEnded; the request's end turns it into an ended writer like the rest.
func closedStreamWriter(c *Context, head *StreamWriter) *StreamWriter {
	sw := &StreamWriter{ctx: c, prev: head}
	sw.refused.Store(errClosed)
	c.streamWriter = sw
	c.publishWriter(sw)
	return sw
}

// publishWriter records the StreamWriter of a detached request where its
// handler's goroutine can read it while another goroutine takes one.
func (c *Context) publishWriter(sw *StreamWriter) {
	if s := c.detachSnap; s != nil {
		s.writer.Store(sw)
	}
}

// takenWriter is a detached request's published StreamWriter, nil before any
// was taken.
func (c *Context) takenWriter() *StreamWriter {
	if s := c.detachSnap; s != nil {
		return s.writer.Load()
	}
	return nil
}

// isWritten is IsWritten without the kept-Context check: c.written, or a
// StreamWriter taken on a detached Context, which does not store it.
func (c *Context) isWritten() bool {
	return c.written || c.detached && c.takenWriter() != nil
}

// refuseDetached is what a response method answers on a detached Context.
func (c *Context) refuseDetached() error {
	if c.takenWriter() != nil {
		return ErrResponseWritten
	}
	return ErrDetached
}

// errStreamEnded is the error a writer of an ended request returns. A pointer
// to the package's variable, so storing it allocates nothing.
var errStreamEnded = &stream.ErrStreamEnded

// closedEnded is a copy of stream.ErrStreamEnded and errClosed a pointer to it:
// the refusal a Close that returned nil stores in the writers of its request
// (celeris#1766). It is a pointer of its own, so that the callers that treat a
// refusal as an ended request (abortedByUs, Unsent, WaitDrain, abortWrite) and
// the ones that answer for a closed writer (Write, Flush, Close) tell the two
// apart by comparing the pointer. WriteHeader returns *r, which is
// ErrStreamEnded either way.
var closedEnded = stream.ErrStreamEnded
var errClosed = &closedEnded

// errHeadBusy and errClosing are the two passing states of a writer's refused,
// neither of them a refusal: the writer is claimed by a call that is building
// its head from the Context (contextHead; the release waits for it, and it
// waits for nothing) or ending its response (Close; the completion done starts
// waits for it, and the release does not). Pointers of their own, so that each
// is told apart by comparing the pointer.
var headBusyEnded, closingEnded = stream.ErrStreamEnded, stream.ErrStreamEnded
var errHeadBusy, errClosing = &headBusyEnded, &closingEnded

// errDone and errDoneClosed are what the end of a detached request (done
// called and the handler returned) stores in its writers (refuseAtDone): each
// answers Write, Flush and WriteHeader with ErrStreamEnded. errDone is a
// writer that is still open, which the completion and, on engines where done
// ends nothing, a Close still end; errDoneClosed is one a Close has ended,
// whose Close answers nil.
var doneEnded, doneClosedEnded = stream.ErrStreamEnded, stream.ErrStreamEnded
var errDone, errDoneClosed = &doneEnded, &doneClosedEnded

// refuses reports whether r, loaded from a writer's refused, is a refusal for
// the calls that answer for a closed writer themselves (Unsent, WaitDrain,
// abortWrite, abortedByUs): not nil, not closed, not one of a detached
// request's end or of the time before it (those concern writes only) and not a
// passing state. abortWrite runs beside a head write (an SSE
// Close while the stream starts).
func refuses(r *error) bool {
	return held(r) && r != errDone && r != errDoneClosed && !late(r)
}

// held reports whether r stays with a Context's writers: a refusal, those of a
// detached request's end included, or a lateRefusal, so that a writer taken
// later is born with it (Context.StreamWriter).
func held(r *error) bool {
	return r != nil && r != errClosed && r != errHeadBusy && r != errClosing
}

// endedStreamWriter returns a writer whose every call returns
// stream.ErrStreamEnded and sends nothing.
func endedStreamWriter(c *Context) *StreamWriter {
	sw := &StreamWriter{ctx: c}
	sw.refused.Store(errStreamEnded)
	return sw
}

// endStreamWriters refuses every StreamWriter taken on this request, from
// now on: each call on one returns stream.ErrStreamEnded and sends nothing,
// whatever goroutine kept it (celeris#1598). On HTTP/1 the writers share the
// connection's response adapter, which the next request on the connection
// reuses: without this, a writer kept past its handler wrote into the next
// response. A writer a before-send function refused keeps its own error.
func (c *Context) endStreamWriters() {
	for sw := c.streamWriter; sw != nil; sw = sw.prev {
		// One load, then one CAS from the value that was read: a writer never
		// closed (nil) or closed (errClosed) costs a single locked operation,
		// as main's CAS did. A closed writer (errClosed) answers nil while the
		// request lasts; once it has ended every call returns ErrStreamEnded,
		// closed or not (the coordinator's ruling, celeris#1766). Only those
		// two values are replaced: a before-send refusal keeps its own error.
		// A failed CAS means another goroutine changed the value (a Close
		// racing the end of the request): read it again.
		for {
			r := sw.refused.Load()
			if r == errHeadBusy {
				// Another goroutine is copying this writer's head out of the
				// Context: wait for the copy, never for a write.
				runtime.Gosched()
				continue
			}
			if r != nil && r != errClosed && r != errClosing && r != errDone && r != errDoneClosed && !late(r) {
				break
			}
			if sw.refused.CompareAndSwap(r, errStreamEnded) {
				break
			}
		}
	}
}

// reclaimUnusedStreamWriter gives the response back when it is "written" only
// because StreamWriter was taken and nothing has been sent through any writer
// taken since, on a Context that is not detached (celeris#835). It reports
// whether it did: the caller (an error or panic path) may then write the
// response itself. The writers taken so far are refused, as at the end of the
// request: the response is no longer theirs, and a goroutine that kept one
// must not write a second response after the one the caller writes.
func (c *Context) reclaimUnusedStreamWriter() bool {
	// detached first: the handler's goroutine comes here while a detached one
	// may be storing streamTakenOnly.
	if c.detached || !c.streamTakenOnly || c.streamUsed.Load() {
		return false
	}
	return c.giveBackStreamWriters()
}

// giveBackStreamWriters is reclaimUnusedStreamWriter's work once it has
// decided to reclaim, kept out of it so that the decision stays inlined at
// HandleStream's end, which every answered request passes.
//
//go:noinline
func (c *Context) giveBackStreamWriters() bool {
	// Not after an interim head: it is on the wire, and the response stays the
	// writer's to finish (celeris#1770).
	if c.interimOnly.Load() {
		return false
	}
	c.endStreamWriters()
	c.streamTakenOnly = false
	c.clearStreamWriter()
	c.written = false
	return true
}

// Attachment sets the Content-Disposition header to "attachment" with the
// given filename, prompting the client to download the response.
func (c *Context) Attachment(filename string) {
	if keptContextCheck {
		c.panicIfKept("Attachment")
	}
	if filename != "" {
		c.SetHeader("content-disposition",
			fmt.Sprintf(`attachment; filename="%s"`, EscapeQuotedString(filename)))
	} else {
		c.SetHeader("content-disposition", "attachment")
	}
}

// Inline sets the Content-Disposition header to "inline" with the given
// filename, suggesting the client display the content in-browser.
func (c *Context) Inline(filename string) {
	if keptContextCheck {
		c.panicIfKept("Inline")
	}
	if filename != "" {
		c.SetHeader("content-disposition",
			fmt.Sprintf(`inline; filename="%s"`, EscapeQuotedString(filename)))
	} else {
		c.SetHeader("content-disposition", "inline")
	}
}

// EscapeQuotedString escapes backslash and double-quote characters for use
// in RFC 7230 quoted-string header values.
func EscapeQuotedString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return s
}
