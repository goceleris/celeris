package celeris_test

// celeris#1811: a response has one Content-Type and one Content-Length. A
// Content-Length set on the Context went out next to the body's own, and on an
// error answer in its place, so the response never completed. These tests read
// the bytes on the wire, with a read deadline.

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/textproto"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/adapters"
	"github.com/goceleris/celeris/middleware/cache"
	"github.com/goceleris/celeris/middleware/debug"
	"github.com/goceleris/celeris/middleware/etag"
	"github.com/goceleris/celeris/middleware/healthcheck"
	"github.com/goceleris/celeris/middleware/idempotency"
	"github.com/goceleris/celeris/middleware/overload"
	"github.com/goceleris/celeris/middleware/recovery"
	"github.com/goceleris/celeris/middleware/singleflight"
	"github.com/goceleris/celeris/middleware/static"
	"github.com/goceleris/celeris/middleware/timeout"
	"github.com/goceleris/celeris/observe"
)

const (
	handlerType1811   = "application/problem+json"
	handlerLength1811 = "100000"
	// largeFile1811 is over the size from which the epoll engine sends a file
	// with sendfile.
	largeFile1811 = 96 << 10
)

// declare1811 is what a handler does before it sends a file: its type and size.
func declare1811(c *celeris.Context) {
	c.SetHeader("Content-Type", handlerType1811)
	c.SetHeader("Content-Length", handlerLength1811)
}

func after1811(write celeris.HandlerFunc) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		declare1811(c)
		return write(c)
	}
}

var (
	string1811    = after1811(func(c *celeris.Context) error { return c.String(200, "ok") })
	json1811      = after1811(func(c *celeris.Context) error { return c.JSON(200, map[string]string{"a": "b"}) })
	emptyBlob1811 = after1811(func(c *celeris.Context) error { return c.Blob(200, "text/plain", nil) })
	error1811     = after1811(func(*celeris.Context) error { return errors.New("probe") })
	httpError1811 = after1811(func(*celeris.Context) error { return celeris.NewHTTPError(418, "teapot") })
	panic1811     = after1811(func(*celeris.Context) error { panic("probe") })
)

type case1811 struct {
	name   string
	path   string // "/"+name unless set
	method string // GET unless set
	header string // extra request header lines, HTTP/1.1 only
	status int
	// ctype is the one Content-Type the response must have; "any" asks for
	// exactly one and does not say which; "none" is an answer with no body,
	// which has no type and may say Content-Length 0 or nothing.
	ctype  string
	length int    // of the body, or what a HEAD declares
	body   string // of the request, HTTP/1.1 only
	// held is the request that is in flight while this one is made.
	held bool
	// success marks a response written by one of the Context's writers.
	success bool
	// native marks an answer only the native HTTP/1 writers give: std's server
	// and HTTP/2 answer a handler that wrote nothing themselves.
	native bool
}

func cases1811() []case1811 {
	ok := func(name, ctype string, n int) case1811 {
		return case1811{name: name, status: 200, ctype: ctype, length: n, success: true}
	}
	answer := func(name string, status, n int) case1811 {
		return case1811{name: name, status: status, ctype: "text/plain", length: n}
	}
	list := []case1811{
		ok("string", handlerType1811, 2),
		ok("json", handlerType1811, 9),
		ok("blob", handlerType1811, 2),
		ok("html", handlerType1811, 2),
		ok("xml", handlerType1811, 15),
		// A response the handler declared no type for keeps the writer's.
		ok("lengthonly", "text/plain", 2),
		answer("error", 500, 21),
		answer("httperror", 418, 6),
		answer("panic", 500, 21),
		answer("timeout", 503, 19),
		answer("nfsilent", 404, 13),
		answer("mnasilent", 405, 22),
		answer("nf404", 404, 13),
		answer("mna405", 405, 22),
		{name: "customstring", status: 503, ctype: handlerType1811, length: 6, success: true},
		{name: "customjson", status: 503, ctype: handlerType1811, length: 9, success: true},
		// The answers a shipped middleware, File and the net/http bridge write
		// for an error.
		{name: "recovery", status: 500, ctype: "application/json", length: 33},
		refused("healthcheck", "/refuse/livez", 503),
		refused("idem400", "/refuse/idem", 400),
		refused("idem409", "/refuse/idem", 409),
		refused("idem413", "/refuse/idemhash", 413),
		refused("idem422", "/refuse/idemhash", 422),
		refused("overload", "/refuse/overload", 503),
		refused("debug403", "/refuse/shut/status", 403),
		refused("debug404", "/refuse/dbg/status", 404),
		refused("debug405", "/refuse/dbg/build", 405),
		refused("debug501", "/refuse/dbg/metrics", 501),
		refused("filerange", "/refuse/file", 416),
		refused("staticrange", "/refuse/static/f.txt", 416),
		refused("adapterfail", "/refuse/adapt", 500),
		ok("file", handlerType1811, 11),
		ok("largefile", handlerType1811, largeFile1811),
		ok("adapt", "any", 2),
		ok("wrapshort", "any", 2),
		ok("wrapnext", handlerType1811, 2),
		// A wrapped middleware that relays an upstream whose declared length
		// is not that of the body it relays.
		ok("wraprelay", "text/x-upstream", 2),
		ok("cachemiss", handlerType1811, 40),
		ok("cachehit", handlerType1811, 40),
		ok("etag", handlerType1811, 40),
		ok("idemfirst", handlerType1811, 40),
		ok("idemreplay", handlerType1811, 40),
		ok("sfleader", handlerType1811, 40),
		ok("sffollower", handlerType1811, 40),
		ok("static", handlerType1811, 11),
	}
	for i := range list {
		switch list[i].name {
		case "cachemiss", "cachehit":
			list[i].path = "/cache"
		case "idemfirst", "idemreplay":
			list[i].path, list[i].method = "/idem", "POST"
			list[i].header = "Idempotency-Key: k1811\r\nContent-Length: 0\r\n"
		case "sfleader", "sffollower":
			list[i].path = "/singleflight"
		case "static":
			list[i].path = "/static/f.txt"
		case "healthcheck":
			list[i].ctype, list[i].length = "application/json", len(`{"status":"unavailable"}`)
		case "idem400":
			list[i].method = "POST"
			list[i].header = "Idempotency-Key: " + strings.Repeat("k", 300) + "\r\nContent-Length: 0\r\n"
		case "idem409":
			list[i].method, list[i].held = "POST", true
			list[i].header = "Idempotency-Key: held\r\nContent-Length: 0\r\n"
		case "idem413":
			list[i].method, list[i].body = "POST", "xx"
			list[i].header = "Idempotency-Key: big\r\nContent-Length: 2\r\n"
		case "idem422":
			list[i].method, list[i].body = "POST", "y"
			list[i].header = "Idempotency-Key: other\r\nContent-Length: 1\r\n"
		case "overload":
			list[i].held = true
		case "debug405":
			list[i].method = "POST"
		case "filerange", "staticrange":
			list[i].header = "Range: bytes=100-200\r\n"
		}
	}
	// HEAD: the GET routes above, and an answer with no body at all, which
	// keeps the length its handler declared.
	for _, c := range slices.Clone(list) {
		switch c.name {
		case "string", "json", "lengthonly", "error", "httperror", "panic", "timeout", "nfsilent", "customstring", "file", "largefile", "healthcheck", "debug404":
			c.method = "HEAD"
			// healthcheck answers a HEAD with NoContent.
			if c.name == "healthcheck" {
				c.ctype, c.length = "none", 0
			}
			list = append(list, c)
		}
	}
	n, _ := strconv.Atoi(handlerLength1811)
	return append(list,
		// NoContent knows its body is empty; a HEAD, a 204 and a 304 keep
		// the declared length.
		case1811{name: "nocontent", status: 200, ctype: handlerType1811, length: 0},
		case1811{name: "nocontent", method: "HEAD", status: 200, ctype: handlerType1811, length: n},
		case1811{name: "notmodified", status: 304, ctype: handlerType1811, length: n},
		// A Pre middleware turns the HEAD into a GET, and the GET of the other
		// into a HEAD: the wire decides.
		case1811{name: "prehead", method: "HEAD", status: 200, ctype: handlerType1811, length: n},
		case1811{name: "preget", status: 200, ctype: handlerType1811, length: 0},
		// The same swap in front of an empty Blob, which decides by the wire too.
		case1811{name: "preheadblob", method: "HEAD", status: 200, ctype: handlerType1811, length: n, success: true},
		case1811{name: "pregetblob", status: 200, ctype: handlerType1811, length: 0, success: true},
		// Two content-type lines of the handler's own, and no writer's: the
		// last one goes out, from NoContent and from the empty answer of a
		// handler that wrote nothing.
		case1811{name: "twice", status: 200, ctype: handlerType1811, length: 0, success: true},
		case1811{name: "twice", method: "HEAD", status: 200, ctype: handlerType1811, length: n, success: true},
		case1811{name: "twicesilent", status: 200, ctype: handlerType1811, length: 0, success: true},
		// The same from the automatic OPTIONS answer, on every writer.
		case1811{name: "twiceoptions", method: "OPTIONS", status: 200, ctype: handlerType1811, length: 0, success: true},
		case1811{name: "emptyblob", status: 200, ctype: handlerType1811, length: 0, success: true},
		case1811{name: "emptyblob", method: "HEAD", status: 200, ctype: handlerType1811, length: n, success: true},
	)
}

// refused is an answer with a status and no body.
func refused(name, path string, status int) case1811 {
	return case1811{name: name, path: path, status: status, ctype: "none"}
}

func routes1811(t *testing.T, s *celeris.Server) {
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	small, large := filepath.Join(dir, "f.txt"), filepath.Join(dir, "large.bin")
	if err := os.WriteFile(small, []byte("static body"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(large, bytes.Repeat([]byte("x"), largeFile1811), 0o600); err != nil {
		t.Fatal(err)
	}
	s.Pre(func(c *celeris.Context) error {
		switch {
		case (c.Path() == "/prehead" || c.Path() == "/preheadblob") && c.Method() == "HEAD":
			c.SetMethod("GET")
		case (c.Path() == "/preget" || c.Path() == "/pregetblob") && c.Method() == "GET":
			c.SetMethod("HEAD")
		}
		return c.Next()
	})
	s.Use(func(c *celeris.Context) error {
		switch p := c.Path(); {
		case p == "/refuse/adapt":
			declare1811(c)
			c.SetMethod("no method")
		case p == "/nf404" || p == "/mna405" || strings.HasPrefix(p, "/static/") || strings.HasPrefix(p, "/refuse/"):
			declare1811(c)
		case p == "/twiceoptions" && c.Method() == "OPTIONS":
			c.AddHeader("content-type", "text/x-first")
			c.AddHeader("content-type", handlerType1811)
			return nil
		case p == "/nfsilent" || p == "/mnasilent":
			declare1811(c)
			c.Abort()
			return nil
		}
		return c.Next()
	})
	s.OnError(func(c *celeris.Context, _ error) {
		switch c.Path() {
		case "/customstring":
			_ = c.String(503, "custom")
		case "/customjson":
			_ = c.JSON(503, map[string]string{"a": "b"})
		}
	})
	get := func(path string, h celeris.HandlerFunc, mw ...celeris.HandlerFunc) {
		s.GET(path, h).Use(mw...)
		s.Handle("HEAD", path, h).Use(mw...)
	}
	get("/string", string1811)
	get("/json", json1811)
	get("/blob", after1811(func(c *celeris.Context) error { return c.Blob(200, "application/octet-stream", []byte("ok")) }))
	get("/html", after1811(func(c *celeris.Context) error { return c.HTML(200, "ok") }))
	get("/xml", after1811(func(c *celeris.Context) error {
		return c.XML(200, struct {
			XMLName struct{} `xml:"a"`
			B       string   `xml:"b"`
		}{B: "1"})
	}))
	get("/lengthonly", func(c *celeris.Context) error {
		c.SetHeader("Content-Length", handlerLength1811)
		return c.String(200, "ok")
	})
	get("/emptyblob", emptyBlob1811)
	get("/nocontent", after1811(func(c *celeris.Context) error { return c.NoContent(200) }))
	get("/prehead", after1811(func(c *celeris.Context) error { return c.NoContent(200) }))
	get("/preget", after1811(func(c *celeris.Context) error { return c.NoContent(200) }))
	get("/preheadblob", emptyBlob1811)
	two := func(c *celeris.Context) {
		c.SetHeader("content-length", handlerLength1811)
		c.AddHeader("content-type", "text/x-first")
		c.AddHeader("content-type", handlerType1811)
	}
	get("/twice", func(c *celeris.Context) error { two(c); return c.NoContent(200) })
	get("/twicesilent", func(c *celeris.Context) error { two(c); return nil })
	s.GET("/twiceoptions", string1811)
	get("/pregetblob", emptyBlob1811)
	get("/notmodified", after1811(func(c *celeris.Context) error { return c.NoContent(304) }))
	get("/error", error1811)
	get("/httperror", httpError1811)
	get("/panic", panic1811)
	get("/customstring", error1811)
	get("/customjson", error1811)
	get("/timeout", after1811(func(*celeris.Context) error {
		time.Sleep(60 * time.Millisecond)
		return context.DeadlineExceeded
	}), timeout.New(timeout.Config{Timeout: 20 * time.Millisecond}))
	get("/recovery", panic1811, recovery.New(recovery.Config{Logger: quiet}))
	s.POST("/mnasilent", string1811)
	s.POST("/mna405", string1811)
	get("/refuse/livez", string1811, healthcheck.New(healthcheck.Config{
		LivePath: "/refuse/livez", LiveChecker: func(*celeris.Context) bool { return false },
	}))
	s.POST("/refuse/idem", func(c *celeris.Context) error {
		time.Sleep(150 * time.Millisecond)
		return c.NoContent(204)
	}).Use(idempotency.New()).Async()
	s.POST("/refuse/idemhash", func(c *celeris.Context) error { return c.NoContent(204) }).
		Use(idempotency.New(idempotency.Config{BodyHash: true, MaxBodyBytes: 1}))
	polling, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	s.GET("/refuse/overload", func(c *celeris.Context) error {
		time.Sleep(150 * time.Millisecond)
		return c.String(200, "ok")
	}).Use(overload.New(overload.Config{
		CollectorProvider: func() *observe.Collector { return nil },
		DepthThresholds:   overload.DepthThresholds{Reject: 1},
		StopContext:       polling,
	})).Async()
	shut := debug.New(debug.Config{Prefix: "/refuse/shut", AuthFunc: func(*celeris.Context) bool { return false }})
	get("/refuse/shut/*p", string1811, shut)
	allowed := debug.New(debug.Config{
		Prefix:    "/refuse/dbg",
		AuthFunc:  func(*celeris.Context) bool { return true },
		Endpoints: map[string]bool{"build": true, "metrics": true},
	})
	get("/refuse/dbg/*p", string1811, allowed)
	s.POST("/refuse/dbg/*p", string1811).Use(allowed)
	get("/refuse/file", func(c *celeris.Context) error { return c.File(small) })
	s.GET("/refuse/static/*p", string1811).Use(static.New(static.Config{Root: dir, Prefix: "/refuse/static"}))
	get("/refuse/adapt", celeris.AdaptFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	get("/file", after1811(func(c *celeris.Context) error { return c.File(small) }))
	get("/largefile", after1811(func(c *celeris.Context) error { return c.File(large) }))

	write := func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }
	get("/adapt", celeris.AdaptFunc(write), func(c *celeris.Context) error {
		declare1811(c)
		return c.Next()
	})
	stop := func(h http.HandlerFunc) celeris.HandlerFunc {
		return adapters.WrapMiddleware(func(http.Handler) http.Handler { return h })
	}
	get("/wrapshort", string1811, stop(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", handlerLength1811)
		_, _ = w.Write([]byte("ok"))
	}))
	get("/wraprelay", string1811, stop(func(w http.ResponseWriter, _ *http.Request) {
		upstream := http.Header{"Content-Type": {"text/x-upstream"}, "Content-Length": {handlerLength1811}}
		for k, v := range upstream {
			w.Header()[k] = v
		}
		_, _ = w.Write([]byte("ok"))
	}))
	get("/wrapnext", string1811, adapters.WrapMiddleware(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", handlerLength1811)
			next.ServeHTTP(w, r)
		})
	}))

	forty := after1811(func(c *celeris.Context) error {
		return c.Blob(200, "text/plain", bytes.Repeat([]byte("a"), 40))
	})
	get("/cache", forty, cache.New())
	get("/etag", forty, etag.New())
	s.POST("/idem", forty).Use(idempotency.New())
	s.GET("/singleflight", func(c *celeris.Context) error {
		time.Sleep(150 * time.Millisecond)
		return forty(c)
	}).Use(singleflight.New()).Async()
	s.GET("/static/*p", string1811).Use(static.New(static.Config{Root: dir, Prefix: "/static"}))
}

type answer1811 struct {
	status        int
	ctype, length []string
	body          int
	err           error // the response did not complete
}

// do1811 sends one request and reads its response off the connection.
type do1811 func(addr, method, path, header, body string) answer1811

func h1Do1811(addr, method, path, header, body string) (a answer1811) {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		a.err = err
		return a
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(conn, method+" "+path+" HTTP/1.1\r\nHost: x\r\n"+header+"\r\n"+body); err != nil {
		a.err = err
		return a
	}
	br := bufio.NewReader(conn)
	tp := textproto.NewReader(br)
	line, err := tp.ReadLine()
	if err != nil {
		a.err = fmt.Errorf("status line: %w", err)
		return a
	}
	if f := strings.Fields(line); len(f) > 1 {
		a.status, _ = strconv.Atoi(f[1])
	}
	h, err := tp.ReadMIMEHeader()
	if err != nil {
		a.err = fmt.Errorf("header: %w", err)
		return a
	}
	a.ctype, a.length = h["Content-Type"], h["Content-Length"]
	if method != "HEAD" && a.status != http.StatusNotModified && a.status != http.StatusNoContent {
		// net/http frames an empty body it was given no length for as chunks.
		if len(a.length) == 0 && slices.Equal(h["Transfer-Encoding"], []string{"chunked"}) {
			got, err := io.Copy(io.Discard, httputil.NewChunkedReader(br))
			a.body = int(got)
			if err == nil {
				_, err = tp.ReadLine() // the empty trailer section
			}
			if err != nil {
				a.err = fmt.Errorf("chunked body: %w", err)
				return a
			}
		} else if len(a.length) == 0 {
			a.err = fmt.Errorf("no Content-Length (Transfer-Encoding %q)", h["Transfer-Encoding"])
			return a
		} else {
			// The first of two lengths that differ is what most clients would
			// read by; the count of lines is checked by the caller.
			n, _ := strconv.Atoi(a.length[0])
			got, err := io.CopyN(io.Discard, br, int64(n))
			a.body = int(got)
			if err != nil {
				a.err = fmt.Errorf("body: %d of %d bytes: %w", got, n, err)
				return a
			}
		}
	}
	// Nothing follows the response.
	_ = conn.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
	if b, err := br.ReadByte(); err == nil {
		a.err = fmt.Errorf("a byte after the response: %q", b)
	}
	return a
}

func h2Do1811(addr, method, path, _, _ string) (a answer1811) {
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		a.err = err
		return a
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(conn, http2.ClientPreface); err != nil {
		a.err = err
		return a
	}
	fr := http2.NewFramer(conn, conn)
	fr.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	// A stream window over the large file.
	_ = fr.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: 1 << 20})
	_ = fr.WriteWindowUpdate(0, 1<<20)
	var hb bytes.Buffer
	enc := hpack.NewEncoder(&hb)
	for _, f := range [][2]string{{":method", method}, {":scheme", "http"}, {":path", path}, {":authority", "x"}} {
		_ = enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]})
	}
	_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: hb.Bytes(), EndStream: true, EndHeaders: true})
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			a.err = fmt.Errorf("read frame: %w", err)
			return a
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				_ = fr.WriteSettingsAck()
			}
		case *http2.MetaHeadersFrame:
			a.status, _ = strconv.Atoi(f.PseudoValue("status"))
			for _, h := range f.Fields {
				switch h.Name {
				case "content-type":
					a.ctype = append(a.ctype, h.Value)
				case "content-length":
					a.length = append(a.length, h.Value)
				}
			}
			if f.StreamEnded() {
				return a
			}
		case *http2.DataFrame:
			a.body += len(f.Data())
			if f.StreamEnded() {
				return a
			}
		case *http2.RSTStreamFrame:
			a.err = fmt.Errorf("RST_STREAM %v", f.ErrCode)
			return a
		case *http2.GoAwayFrame:
			a.err = fmt.Errorf("GOAWAY %v", f.ErrCode)
			return a
		}
	}
}

// check1811 asks do for c's response and reports what of it is wrong. lengthOptional is
// for HTTP/2, where a response without a content-length is whole.
func check1811(t *testing.T, do do1811, addr string, c case1811, lengthOptional bool) {
	t.Helper()
	method, path := c.method, c.path
	if method == "" {
		method = "GET"
	}
	if path == "" {
		path = "/" + c.name
	}
	var a answer1811
	switch {
	case c.name == "cachehit" || c.name == "idemreplay":
		// The case before it stored the response.
		a = do(addr, method, path, c.header, c.body)
	case c.name == "idem422":
		// The key is taken by another body first.
		do(addr, method, path, strings.Replace(c.header, "Content-Length: 1", "Content-Length: 0", 1), "")
		a = do(addr, method, path, c.header, c.body)
	case c.name == "sffollower" || c.held:
		first := make(chan answer1811, 1)
		go func() { first <- do(addr, method, path, c.header, c.body) }()
		time.Sleep(40 * time.Millisecond)
		a = do(addr, method, path, c.header, c.body)
		<-first
	default:
		a = do(addr, method, path, c.header, c.body)
	}
	if a.err != nil {
		t.Errorf("status %d, Content-Type %q, Content-Length %q: %v", a.status, a.ctype, a.length, a.err)
		return
	}
	if a.status != c.status {
		t.Errorf("status %d, want %d", a.status, c.status)
	}
	// net/http sends neither line on a 304; a native engine sends both.
	if c.status == http.StatusNotModified && len(a.ctype) == 0 && len(a.length) == 0 {
		return
	}
	if c.ctype == "none" {
		if len(a.ctype) != 0 || len(a.length) > 1 || (len(a.length) == 1 && a.length[0] != "0") || a.body != 0 {
			t.Errorf("Content-Type %q, Content-Length %q, body %d bytes, want no type and no body", a.ctype, a.length, a.body)
		}
		return
	}
	if len(a.ctype) != 1 || (c.ctype != "any" && a.ctype[0] != c.ctype) {
		t.Errorf("Content-Type %q, want one line, %s", a.ctype, c.ctype)
	}
	want := strconv.Itoa(c.length)
	if (len(a.length) != 1 || a.length[0] != want) && (!lengthOptional || len(a.length) != 0) {
		t.Errorf("Content-Length %q, want one line, %s", a.length, want)
	}
	wantBody := c.length
	if method == "HEAD" || c.status == http.StatusNotModified {
		wantBody = 0
	}
	if a.body != wantBody {
		t.Errorf("body %d bytes, want %d", a.body, wantBody)
	}
}

func start1811(t *testing.T, eng celeris.EngineType, proto celeris.Protocol) string {
	t.Helper()
	cfg := celeris.Config{
		Engine: eng, Protocol: proto, Addr: "127.0.0.1:0", ShutdownTimeout: 2 * time.Second,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if eng != celeris.Std {
		cfg.Workers = 2
	}
	s := celeris.New(cfg)
	routes1811(t, s)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithContext(ctx) }()
	for range 600 {
		select {
		case err := <-done:
			cancel()
			t.Skipf("engine %v did not start here: %v", eng, err)
		default:
		}
		if a := s.Addr(); a != nil {
			t.Cleanup(func() {
				cancel()
				if err := <-done; err != nil {
					t.Log(err)
				}
			})
			if info := s.EngineInfo(); info == nil || info.Type != eng {
				t.Fatalf("engine %+v runs, want %v", info, eng)
			}
			return a.String()
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	t.Fatalf("engine %v: no address", eng)
	return ""
}

func TestOneContentTypeAndLength1811(t *testing.T) {
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll, celeris.IOUring, celeris.Adaptive)
	}
	for _, eng := range engines {
		for _, proto := range []struct {
			name string
			p    celeris.Protocol
			do   do1811
		}{{"h1", celeris.HTTP1, h1Do1811}, {"h2", celeris.H2C, h2Do1811}} {
			t.Run(eng.String()+"/"+proto.name, func(t *testing.T) {
				addr := start1811(t, eng, proto.p)
				for _, c := range cases1811() {
					h2 := proto.name == "h2"
					// The HTTP/2 client here sends no request header of its own.
					if h2 && c.header != "" {
						continue
					}
					if c.native && (eng == celeris.Std || h2) {
						continue
					}
					method := c.method
					if method == "" {
						method = "GET"
					}
					t.Run(method+"/"+c.name, func(t *testing.T) { check1811(t, proto.do, addr, c, h2) })
				}
			})
		}
	}
}

// ToHandler runs under a net/http server, on HTTP/1.1 and HTTP/2, with no
// Server: no custom error handler and no middleware chain.
func TestToHandlerOneContentTypeAndLength1811(t *testing.T) {
	handlers := map[string]celeris.HandlerFunc{
		"string": string1811, "json": json1811, "emptyblob": emptyBlob1811,
		"error": error1811, "httperror": httpError1811, "panic": panic1811,
		"nocontent": after1811(func(c *celeris.Context) error { return c.NoContent(200) }),
	}
	mux := http.NewServeMux()
	for name, h := range handlers {
		mux.Handle("/"+name, celeris.ToHandler(h))
		// The same answers once a StreamWriter has been taken, which is the
		// other of ToHandler's two buffered writers.
		mux.Handle("/taken/"+name, celeris.ToHandler(func(c *celeris.Context) error {
			_ = c.StreamWriter()
			return h(c)
		}))
	}
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)
	srv := &http.Server{Handler: mux, Protocols: &protocols, ErrorLog: slog.NewLogLogger(slog.NewTextHandler(io.Discard, nil), slog.LevelError)}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	for _, proto := range []struct {
		name string
		do   do1811
	}{{"h1", h1Do1811}, {"h2", h2Do1811}} {
		for _, c := range cases1811() {
			h, known := handlers[c.name]
			if !known || h == nil {
				continue
			}
			method := c.method
			if method == "" {
				method = "GET"
			}
			t.Run(proto.name+"/"+method+"/"+c.name, func(t *testing.T) {
				// ToHandler answers a panic itself, with no header of the
				// handler's and no type of its own (net/http sniffs one).
				if c.name == "panic" {
					c.ctype = "text/plain; charset=utf-8"
				}
				check1811(t, proto.do, ln.Addr().String(), c, false)
			})
			// An error after a StreamWriter was taken and not used is answered
			// by ToHandler's other buffered writer.
			if c.name == "error" || c.name == "httperror" {
				taken := c
				taken.path = "/taken/" + c.name
				t.Run(proto.name+"/"+method+"/taken/"+c.name, func(t *testing.T) {
					check1811(t, proto.do, ln.Addr().String(), taken, false)
				})
			}
		}
	}
}
