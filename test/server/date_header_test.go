package celeris_test

// The Date field of a response is an HTTP-date, which says GMT (RFC 9110
// sections 5.6.7 and 6.6.1), and a response has one: a handler that sets its own
// gets that one. These tests read the head on the wire, on every engine.

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"
	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/cache"
)

// ownDate is the date the handlers set: not one a clock gives now.
const ownDate = "Tue, 15 Nov 1994 08:12:31 GMT"

type dateCase struct {
	name   string
	method string // GET unless set
	h      celeris.HandlerFunc
	// always: the handler sets ownDate whatever the request says.
	always bool
	// native: only the native HTTP/1 writer is asked for this one.
	native bool
	// capital: a name with a capital reaches the writer as given. Not asked of
	// the native engines on HTTP/2, which send the name on with its capital.
	capital bool
	// async: the route is marked Async, so its response is queued.
	async bool
}

func dateCases(t *testing.T) []dateCase {
	dir := t.TempDir()
	small, large := filepath.Join(dir, "small.txt"), filepath.Join(dir, "large.txt")
	if err := os.WriteFile(small, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Over the size from which the epoll engine sends a file with sendfile.
	if err := os.WriteFile(large, bytes.Repeat([]byte("a"), 96<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	blob := func(status int, ctype string) celeris.HandlerFunc {
		return func(c *celeris.Context) error { return c.Blob(status, ctype, []byte("ok")) }
	}
	stream := func(c *celeris.Context) error {
		sw := c.StreamWriter()
		if err := sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}}); err != nil {
			return err
		}
		if _, err := sw.Write([]byte("ok")); err != nil {
			return err
		}
		return sw.Close()
	}
	// The two ways a name reaches a writer as the caller spelt it
	// (Context.SetHeader lower-cases its name).
	set := func(write celeris.HandlerFunc) celeris.HandlerFunc {
		return func(c *celeris.Context) error {
			c.SetResponseHeaders([][2]string{{"Date", ownDate}})
			return write(c)
		}
	}
	given := func(body bool, fields ...[2]string) celeris.HandlerFunc {
		return func(c *celeris.Context) error {
			sw := c.StreamWriter()
			if err := sw.WriteHeader(200, fields); err != nil {
				return err
			}
			if body {
				if _, err := sw.Write([]byte("ok")); err != nil {
					return err
				}
			}
			return sw.Close()
		}
	}
	const older = "Mon, 14 Nov 1994 08:12:31 GMT"
	capitals := []dateCase{
		// Written whole.
		{name: "set-blob", h: set(blob(200, "text/plain"))},
		{name: "set-nocontent", h: set(func(c *celeris.Context) error { return c.NoContent(204) })},
		// A list of two that ends in content-length.
		{name: "set-headlength", method: "HEAD", h: func(c *celeris.Context) error {
			c.SetResponseHeaders([][2]string{{"DATE", ownDate}, {"content-length", "5"}})
			return c.NoContent(200)
		}},
		{name: "set-buffered", h: func(c *celeris.Context) error {
			c.BufferResponse()
			if err := set(blob(200, "text/plain"))(c); err != nil {
				return err
			}
			return c.FlushResponse()
		}},
		{name: "set-file", h: set(func(c *celeris.Context) error { return c.File(small) })},
		{name: "set-headfile", method: "HEAD", h: set(func(c *celeris.Context) error { return c.File(small) })},
		{name: "set-largefile", h: set(func(c *celeris.Context) error { return c.File(large) })},
		// The head of a stream: from the Context's list, then from the caller's.
		{name: "set-stream", h: set(stream)},
		{name: "given-stream", h: given(true, [2]string{"Date", ownDate})},
		{name: "given-detached", h: func(c *celeris.Context) error {
			done := c.Detach()
			defer done()
			return given(true, [2]string{"Date", ownDate})(c)
		}},
		{name: "given-headlength", method: "HEAD", h: given(false, [2]string{"content-length", "5"}, [2]string{"Date", ownDate})},
		{name: "given-headnolength", method: "HEAD", h: given(false, [2]string{"Date", ownDate})},
		// The last of two, whatever their case.
		{name: "set-twice", native: true, h: func(c *celeris.Context) error {
			c.SetResponseHeaders([][2]string{{"Date", older}, {"DATE", ownDate}})
			return c.String(200, "ok")
		}},
		{name: "given-twice", native: true, h: given(true, [2]string{"date", older}, [2]string{"Date", ownDate})},
	}
	for i := range capitals {
		capitals[i].always = true
		// A given head is lower-cased for HTTP/2 (celeris#1777).
		capitals[i].capital = !strings.HasPrefix(capitals[i].name, "given-")
	}
	return append(capitals, []dateCase{
		{name: "json", h: blob(200, "application/json")},
		{name: "plain", h: blob(200, "text/plain")},
		{name: "html", h: blob(200, "text/html; charset=utf-8")},
		{name: "xml", h: blob(200, "application/xml")},
		{name: "binary", h: blob(200, "application/octet-stream")},
		{name: "othertype", h: blob(200, "text/csv")},
		{name: "async-json", async: true, h: blob(200, "application/json")},
		{name: "async-othertype", async: true, h: blob(200, "text/csv")},
		{name: "morefields", h: func(c *celeris.Context) error {
			c.SetHeader("vary", "accept")
			return c.String(200, "ok")
		}},
		{name: "notfound", h: blob(404, "text/plain")},
		{name: "nocontent", h: func(c *celeris.Context) error { return c.NoContent(204) }},
		// With a date set first this is a list of two that ends in
		// content-length.
		{name: "headlength", method: "HEAD", h: func(c *celeris.Context) error {
			c.SetHeader("content-length", "5")
			return c.NoContent(200)
		}},
		{name: "file", h: func(c *celeris.Context) error { return c.File(small) }},
		{name: "largefile", h: func(c *celeris.Context) error { return c.File(large) }},
		{name: "stream", h: stream},
		{name: "streamhead", method: "HEAD", h: func(c *celeris.Context) error {
			sw := c.StreamWriter()
			if err := sw.WriteHeader(200, [][2]string{{"content-length", "5"}}); err != nil {
				return err
			}
			return sw.Close()
		}},
		{name: "detached", h: func(c *celeris.Context) error {
			done := c.Detach()
			defer done()
			return stream(c)
		}},
		{name: "adapted", always: true, h: celeris.AdaptFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Date", ownDate) // as a reverse proxy copies its upstream's
			_, _ = w.Write([]byte("ok"))
		})},
		// A handler that set two gets the last one.
		{name: "twice", always: true, native: true, h: func(c *celeris.Context) error {
			c.AddHeader("date", "Mon, 14 Nov 1994 08:12:31 GMT")
			c.AddHeader("date", ownDate)
			return c.String(200, "ok")
		}},
	}...)
}

func startDate(t *testing.T, eng celeris.EngineType, proto celeris.Protocol, cases []dateCase) string {
	t.Helper()
	cfg := celeris.Config{
		Engine: eng, Protocol: proto, Addr: "127.0.0.1:0", ShutdownTimeout: 2 * time.Second,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if eng != celeris.Std {
		cfg.Workers = 2
	}
	s := celeris.New(cfg)
	for _, c := range cases {
		h := c.h
		wrapped := func(ctx *celeris.Context) error {
			if ctx.Header("x-own-date") != "" {
				ctx.SetHeader("Date", ownDate)
			}
			return h(ctx)
		}
		var route *celeris.Route
		if c.method == "HEAD" {
			route = s.HEAD("/"+c.name, wrapped)
		} else {
			route = s.GET("/"+c.name, wrapped)
		}
		if c.async {
			route.Async()
		}
	}
	// The second request is answered from the cache, with the headers the first
	// handler set.
	s.GET("/cached", func(c *celeris.Context) error {
		c.SetHeader("Date", ownDate)
		return c.String(200, "ok")
	}).Use(cache.New())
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

// h1Dates returns the values of every Date line of the response's head, as they
// are on the wire.
func h1Dates(t *testing.T, addr, method, path string, own bool) (dates []string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	req := method + " " + path + " HTTP/1.1\r\nHost: x\r\nConnection: close\r\n"
	if own {
		req += "X-Own-Date: 1\r\n"
	}
	if _, err := io.WriteString(conn, req+"\r\n"); err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read: %v after %q", err, raw[:min(len(raw), 300)])
	}
	head, _, ok := strings.Cut(string(raw), "\r\n\r\n")
	if !ok || !strings.HasPrefix(head, "HTTP/1.1 ") {
		t.Fatalf("no response head: %q", raw[:min(len(raw), 300)])
	}
	for _, line := range strings.Split(head, "\r\n")[1:] {
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			t.Fatalf("broken header line %q in %q", line, head)
		}
		if strings.EqualFold(name, "date") {
			dates = append(dates, strings.TrimSpace(value))
		}
	}
	return dates
}

func h2Dates(t *testing.T, addr, method, path string, own bool) (dates []string) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, http2.ClientPreface); err != nil {
		t.Fatal(err)
	}
	fr := http2.NewFramer(conn, conn)
	fr.ReadMetaHeaders = hpack.NewDecoder(4096, nil)
	_ = fr.WriteSettings(http2.Setting{ID: http2.SettingInitialWindowSize, Val: 1 << 20})
	_ = fr.WriteWindowUpdate(0, 1<<20)
	var hb bytes.Buffer
	enc := hpack.NewEncoder(&hb)
	fields := [][2]string{{":method", method}, {":scheme", "http"}, {":path", path}, {":authority", "x"}}
	if own {
		fields = append(fields, [2]string{"x-own-date", "1"})
	}
	for _, f := range fields {
		_ = enc.WriteField(hpack.HeaderField{Name: f[0], Value: f[1]})
	}
	_ = fr.WriteHeaders(http2.HeadersFrameParam{StreamID: 1, BlockFragment: hb.Bytes(), EndStream: true, EndHeaders: true})
	for {
		f, err := fr.ReadFrame()
		if err != nil {
			t.Fatalf("read frame: %v", err)
		}
		switch f := f.(type) {
		case *http2.SettingsFrame:
			if !f.IsAck() {
				_ = fr.WriteSettingsAck()
			}
		case *http2.MetaHeadersFrame:
			// The HEADERS of the response are all this reads.
			for _, h := range f.Fields {
				if h.Name == "date" {
					dates = append(dates, h.Value)
				}
			}
			return dates
		case *http2.RSTStreamFrame:
			t.Fatalf("RST_STREAM %v", f.ErrCode)
		case *http2.GoAwayFrame:
			t.Fatalf("GOAWAY %v", f.ErrCode)
		}
	}
}

func checkOwnDate(t *testing.T, dates []string) {
	t.Helper()
	if !slices.Equal(dates, []string{ownDate}) {
		t.Errorf("Date %q, want the handler's alone, %q", dates, ownDate)
	}
}

func checkEngineDate(t *testing.T, dates []string) {
	t.Helper()
	if len(dates) != 1 {
		t.Errorf("Date %q, want one", dates)
		return
	}
	if !strings.HasSuffix(dates[0], " GMT") {
		t.Errorf("Date %q does not end in GMT", dates[0])
	}
	at, err := http.ParseTime(dates[0])
	if err != nil {
		t.Errorf("http.ParseTime: %v", err)
	} else if d := time.Since(at); d < -time.Minute || d > time.Minute {
		t.Errorf("Date %q is %v from now", dates[0], d)
	}
}

func TestDateHeader(t *testing.T) {
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll, celeris.IOUring, celeris.Adaptive)
	}
	cases := dateCases(t)
	for _, eng := range engines {
		native := eng != celeris.Std
		t.Run(eng.String()+"/h1", func(t *testing.T) {
			addr := startDate(t, eng, celeris.HTTP1, cases)
			for _, c := range cases {
				if c.native && !native {
					continue
				}
				method := c.method
				if method == "" {
					method = "GET"
				}
				if !c.always {
					t.Run(c.name, func(t *testing.T) { checkEngineDate(t, h1Dates(t, addr, method, "/"+c.name, false)) })
				}
				t.Run(c.name+"/own", func(t *testing.T) { checkOwnDate(t, h1Dates(t, addr, method, "/"+c.name, true)) })
			}
			for _, name := range []string{"cachefill", "cachehit"} {
				t.Run(name, func(t *testing.T) { checkOwnDate(t, h1Dates(t, addr, "GET", "/cached", false)) })
			}
		})
		t.Run(eng.String()+"/h2", func(t *testing.T) {
			addr := startDate(t, eng, celeris.H2C, cases)
			for _, c := range cases {
				if c.native || (c.capital && native) {
					continue
				}
				method := c.method
				if method == "" {
					method = "GET"
				}
				if !c.always {
					t.Run(c.name, func(t *testing.T) {
						checkEngineDate(t, h2Dates(t, addr, method, "/"+c.name, false))
					})
				}
				t.Run(c.name+"/own", func(t *testing.T) { checkOwnDate(t, h2Dates(t, addr, method, "/"+c.name, true)) })
			}
		})
	}
}
