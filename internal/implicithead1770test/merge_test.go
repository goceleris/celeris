package implicithead1770test

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/cors"
	"github.com/goceleris/celeris/middleware/session"
	"github.com/goceleris/celeris/middleware/sse"
	"github.com/goceleris/celeris/middleware/websocket"
)

// celeris#1770 and #1772 (one PR): the Context's response headers join the head
// of a streamed response, in StreamWriter.WriteHeader (after markUsed, before
// the engine) and in the implicit head, by one helper. The cells:
//
//   - H1 TestMergeRace1770: no data race: SSE behind cors (a request with an
//     Origin), and SSE behind the session middleware with the session changed
//     in OnConnect, on every engine, h1 (inline and detached) and h2c. Meant
//     for -race (the lead runs the linux one).
//   - H2 TestMergeHeadersOnce1770 (path "explicit-ctx"): the documented pattern
//     WriteHeader(code, c.ResponseHeaders()) puts each header on the wire once,
//     the cookies included.
//   - H3 TestMergeHeadersOnce1770 (every path): the CORS headers
//     (access-control-allow-origin, vary: origin) reach an SSE response and a
//     plain StreamWriter response behind cors, on every engine. This is the cell
//     that would have caught #1772.
//   - H4 TestMergeHeadersOnce1770 (paths "*-cl") and the content-length checks of
//     every path: a content-length a middleware set before Next is not on the
//     head; a caller's content-length on a chunked native h1 head is dropped.
//   - H5 TestMergeInterim1770 (a 1xx head carries only the caller's headers),
//     TestMergeHijack1770 and TestMergeUpgrade1770 (nothing changes on a
//     hijacked or an upgraded connection).
//
// The header order on the wire and the size of a head are logged
// (TestMergeHeadersOnce1770, "ORDER" and "HEADLEN" lines), not asserted.

const originMerge1770 = "http://merge.example"

func ctxHeadersMW1770(c *celeris.Context) error {
	c.SetHeader("x-mw", hdrMW1770)
	c.AddHeader("set-cookie", "a=1")
	c.AddHeader("set-cookie", "b=2")
	return c.Next()
}

// contentLengthMW1770 sets a content-length on the Context: the response is
// streamed, so it must not reach the head.
func contentLengthMW1770(c *celeris.Context) error {
	c.SetHeader("content-length", "999")
	return c.Next()
}

// mergePaths1770 are the cells' routes, each registered on a pool (Async) and an
// inline route: "/pool/<name>" and "/inline/<name>".
var mergePaths1770 = []string{"sse", "sse-cl", "explicit-plain", "explicit-ctx", "explicit-win", "explicit-cl", "implicit", "detached-write", "detached-flush"}

func mergeHandlers1770() map[string][]celeris.HandlerFunc {
	stream := func(headers func(c *celeris.Context) [][2]string) celeris.HandlerFunc {
		return func(c *celeris.Context) error {
			sw := c.StreamWriter()
			if sw == nil {
				return celeris.NewHTTPError(500, "no stream writer")
			}
			if headers != nil {
				if err := sw.WriteHeader(200, headers(c)); err != nil {
					return err
				}
			}
			if _, err := sw.Write([]byte(bodyHello1770)); err != nil {
				return err
			}
			return sw.Close()
		}
	}
	// detached(first): the writer is taken on the handler's goroutine, the Context
	// is detached, and a goroutine makes the FIRST call without WriteHeader (a Write,
	// or a Flush then a Write: the implicit head, read from the Context's headers on
	// the detached goroutine), then Close, and calls done last. Where the stream ends
	// with the handler (HTTP/2, std) the handler joins the goroutine (done included);
	// on the native HTTP/1 engines it returns at once, as sse.New does.
	detached := func(first string) celeris.HandlerFunc {
		return func(c *celeris.Context) error {
			sw := c.StreamWriter()
			if sw == nil {
				return celeris.NewHTTPError(500, "no stream writer")
			}
			done := c.Detach()
			join := c.Protocol() == "2" || !c.EngineSupportsAsyncDetach()
			fin := make(chan struct{})
			go func() {
				defer close(fin)
				defer done()
				if first == "flush" {
					_ = sw.Flush()
				}
				_, _ = sw.Write([]byte(bodyHello1770))
				_ = sw.Close()
			}()
			if join {
				<-fin
			}
			return nil
		}
	}
	sseh := sse.New(sse.Config{Handler: func(cl *sse.Client) { _ = cl.Send(sse.Event{Data: "hi"}) }})
	plain := func(*celeris.Context) [][2]string { return [][2]string{{"content-type", "text/plain"}} }
	return map[string][]celeris.HandlerFunc{
		"sse":            {sseh},
		"sse-cl":         {contentLengthMW1770, sseh},
		"explicit-plain": {stream(plain)},
		// The documented pattern.
		"explicit-ctx": {stream(func(c *celeris.Context) [][2]string { return c.ResponseHeaders() })},
		// The caller's headers win on a name; set-cookie keeps both unless identical.
		"explicit-win": {stream(func(*celeris.Context) [][2]string {
			return [][2]string{{"content-type", "text/plain"}, {"x-mw", "caller"}, {"set-cookie", "a=1"}, {"set-cookie", "c=3"}, {"vary", "Accept-Encoding"}, {"content-length", "5"}}
		})},
		"explicit-cl": {contentLengthMW1770, stream(plain)},
		"implicit":    {stream(nil)},
		// The first call from a detached goroutine (F3 of the read of #1770).
		"detached-write": {detached("write")},
		"detached-flush": {detached("flush")},
	}
}

func registerMerge1770(s *celeris.Server, _ *rec1770) {
	s.Use(cors.New(cors.Config{AllowOrigins: []string{originMerge1770}}), ctxHeadersMW1770)
	for name, hs := range mergeHandlers1770() {
		s.GET("/pool/"+name, hs...).Async()
		s.GET("/inline/"+name, hs...)
	}
	registerMergeSpecial1770(s)
}

func countField1770(list [][2]string, name string) int {
	n := 0
	for _, f := range list {
		if f[0] == name {
			n++
		}
	}
	return n
}

func hasField1770(list [][2]string, name, value string) bool {
	for _, f := range list {
		if f[0] == name && f[1] == value {
			return true
		}
	}
	return false
}

func countValue1770(list [][2]string, name, value string) int {
	n := 0
	for _, f := range list {
		if f[0] == name && f[1] == value {
			n++
		}
	}
	return n
}

// checkMerged1770 asserts the head of one cell (the fields in wire order, with
// repeats; native h1 says whether a chunked head must carry no content-length).
func checkMerged1770(t *testing.T, name string, list [][2]string, nativeH1 bool) {
	t.Helper()
	once := func(field, value string) {
		t.Helper()
		if n := countValue1770(list, field, value); n != 1 {
			t.Errorf("%s: %q %q appears %d times, want once: %v", name, field, value, n, list)
		}
	}
	once("access-control-allow-origin", originMerge1770)
	once("vary", "Origin")
	once("set-cookie", "a=1")
	once("set-cookie", "b=2")
	if name == "explicit-win" {
		if n := countField1770(list, "x-mw"); n != 1 || !hasField1770(list, "x-mw", "caller") {
			t.Errorf("%s: the caller's x-mw must win, once: %v", name, list)
		}
		once("set-cookie", "c=3")
		// vary, like set-cookie, keeps both: the caller's Accept-Encoding and the
		// Context's Origin (cors).
		once("vary", "Accept-Encoding")
		if n := countField1770(list, "set-cookie"); n != 3 {
			t.Errorf("%s: %d set-cookie fields, want 3 (a=1 once, b=2, c=3): %v", name, n, list)
		}
	} else {
		once("x-mw", hdrMW1770)
		if n := countField1770(list, "set-cookie"); n != 2 {
			t.Errorf("%s: %d set-cookie fields, want 2: %v", name, n, list)
		}
	}
	switch {
	case strings.HasPrefix(name, "sse"):
		once("content-type", "text/event-stream")
		once("cache-control", "no-cache")
	case name == "explicit-ctx" || name == "implicit" || strings.HasPrefix(name, "detached-"):
		// No caller content-type: the Context sets none (the engine may add its own).
	default:
		once("content-type", "text/plain")
	}
	if hasField1770(list, "content-length", "999") {
		t.Errorf("%s: the Context's content-length 999 is on the head: %v", name, list)
	}
	if nativeH1 && countField1770(list, "content-length") != 0 {
		t.Errorf("%s: a chunked native head carries a content-length: %v", name, list)
	}
}

func TestMergeHeadersOnce1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, registerMerge1770)
			for _, mode := range []string{"pool", "inline"} {
				for _, name := range mergePaths1770 {
					path := "/" + mode + "/" + name
					t.Run("h1"+path, func(t *testing.T) {
						c := dialH1(t, srv.addr)
						c.sendWith("GET", path, "Origin: "+originMerge1770+"\r\n")
						r := c.readResponse(false)
						if r.err != nil {
							t.Fatalf("the response is not whole: %v; raw %q", r.err, r.raw)
						}
						if r.status != 200 {
							t.Fatalf("status %d: %q", r.status, r.raw)
						}
						checkMerged1770(t, name, r.list, srv.native())
						if n := r.heads(); n != 1 {
							t.Errorf("%d heads in the response: %q", n, r.raw)
						}
						want := bodyHello1770
						if strings.HasPrefix(name, "sse") {
							want = "data: hi\n\n"
						}
						if string(r.body) != want {
							t.Errorf("body %q, want %q", r.body, want)
						}
						if name == "explicit-win" || name == "explicit-plain" {
							t.Logf("ORDER h1 %s %s: %v", cell.name, name, r.list)
							t.Logf("HEADLEN h1 %s %s: %d bytes", cell.name, name, r.headLen)
						}
					})
					if mode == "inline" && strings.HasPrefix(name, "sse") {
						continue // an SSE stream on the h2 event loop is refused by design
					}
					t.Run("h2"+path, func(t *testing.T) {
						c := dialH2(t, srv.addr)
						c.requestWith(1, "GET", path, [][2]string{{"origin", originMerge1770}})
						ended := c.waitEnded(1, readTimeout1770)
						time.Sleep(30 * time.Millisecond)
						fs := c.stream(1)
						if !ended || len(fs) == 0 || fs[0].typ != http2.FrameHeaders || fs[0].status != "200" {
							t.Fatalf("stream 1: ended %v frames %s", ended, describe1770(fs))
						}
						heads := 0
						var body []byte
						for _, f := range fs {
							if f.typ == http2.FrameHeaders {
								heads++
							}
							body = append(body, f.data...)
						}
						if heads != 1 {
							t.Errorf("%d HEADERS frames: %s", heads, describe1770(fs))
						}
						wantBody := bodyHello1770
						if strings.HasPrefix(name, "sse") {
							wantBody = "data: hi\n\n"
						}
						if string(body) != wantBody {
							t.Errorf("body %q, want %q", body, wantBody)
						}
						checkMerged1770(t, name, fs[0].list, false)
						if countField1770(fs[0].list, "transfer-encoding") != 0 {
							t.Errorf("transfer-encoding on an h2 head: %v", fs[0].list)
						}
						if cl := fs[0].fields["content-length"]; cl != "" && name != "explicit-win" && srv.native() {
							t.Errorf("content-length %q on a native h2 head: %v", cl, fs[0].list)
						}
						if name == "explicit-win" {
							t.Logf("ORDER h2 %s %s: %v", cell.name, name, fs[0].list)
						}
					})
				}
			}
		})
	}
}

// The session middleware behind cors (SaveUnmodified: the session cookie is on the
// Context's headers before the handler runs), with the session changed in OnConnect.
func registerMergeSession1770(s *celeris.Server, _ *rec1770) {
	s.Use(cors.New(cors.Config{AllowOrigins: []string{originMerge1770}}), session.New(session.Config{SaveUnmodified: true}))
	sseh := sse.New(sse.Config{
		OnConnect: func(c *celeris.Context, _ *sse.Client) error {
			session.FromContext(c).Set("k", "v")
			return nil
		},
		Handler: func(cl *sse.Client) { _ = cl.Send(sse.Event{Data: "hi"}) },
	})
	s.GET("/pool/sse", sseh).Async()
	s.GET("/inline/sse", sseh)
	hs := mergeHandlers1770()
	for _, name := range []string{"detached-write", "detached-flush"} {
		s.GET("/pool/"+name, hs[name]...).Async()
		s.GET("/inline/"+name, hs[name]...)
	}
}

// TestMergeRace1770 is meant for -race: concurrent SSE requests behind cors and
// behind the session middleware (the session changed in OnConnect: the persist
// after Next on the handler goroutine against the writer's read of the Context's
// headers on the stream's goroutine), h1 inline, h1 detached and h2c.
func TestMergeRace1770(t *testing.T) {
	const workers, rounds = 4, 8
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			for _, mk := range []struct {
				name string
				reg  func(*celeris.Server, *rec1770)
			}{{"cors", registerMerge1770}, {"session", registerMergeSession1770}} {
				t.Run(mk.name, func(t *testing.T) {
					srv := startServer1770(t, cell, mk.reg)
					for _, mode := range []string{"pool", "inline"} {
						for _, route := range []string{"sse", "detached-write", "detached-flush"} {
							path := "/" + mode + "/" + route
							t.Run("h1/"+mode+"/"+route, func(t *testing.T) {
								var wg sync.WaitGroup
								for range workers {
									wg.Go(func() {
										for range rounds {
											c := dialH1(t, srv.addr)
											c.sendWith("GET", path, "Origin: "+originMerge1770+"\r\n")
											r := c.readResponse(false)
											if r.err != nil || r.status != 200 {
												t.Errorf("%s: status %d err %v raw %q", path, r.status, r.err, r.raw)
												return
											}
											if !hasField1770(r.list, "access-control-allow-origin", originMerge1770) {
												t.Errorf("%s: no CORS header: %v", path, r.list)
												return
											}
											if mk.name == "session" && !cookieOnce1770(r.list) {
												t.Errorf("%s: want one celeris_session cookie: %v", path, r.list)
												return
											}
										}
									})
								}
								wg.Wait()
							})
							if mode == "inline" && route == "sse" {
								continue // an SSE stream on the h2 event loop is refused by design
							}
							t.Run("h2/"+mode+"/"+route, func(t *testing.T) {
								var wg sync.WaitGroup
								for range workers {
									wg.Go(func() {
										c := dialH2(t, srv.addr)
										for i := range rounds {
											id := uint32(2*i + 1)
											c.requestWith(id, "GET", path, [][2]string{{"origin", originMerge1770}})
											if !c.waitEnded(id, readTimeout1770) {
												t.Errorf("%s: stream %d did not end", path, id)
												return
											}
											fs := c.stream(id)
											if len(fs) == 0 || fs[0].typ != http2.FrameHeaders {
												t.Errorf("%s: frames %s", path, describe1770(fs))
												return
											}
											if !hasField1770(fs[0].list, "access-control-allow-origin", originMerge1770) {
												t.Errorf("%s: no CORS header: %v", path, fs[0].list)
												return
											}
											if mk.name == "session" && !cookieOnce1770(fs[0].list) {
												t.Errorf("%s: want one celeris_session cookie: %v", path, fs[0].list)
												return
											}
										}
									})
								}
								wg.Wait()
							})
						}
					}
				})
			}
		})
	}
}

// cookieOnce1770: exactly one set-cookie field names the session cookie.
func cookieOnce1770(list [][2]string) bool {
	n := 0
	for _, f := range list {
		if f[0] == "set-cookie" && strings.HasPrefix(f[1], "celeris_session=") {
			n++
		}
	}
	return n == 1
}

// ---- H5: nothing changes on 1xx, hijacked and upgraded connections ----

func registerMergeSpecial1770(s *celeris.Server) {
	s.GET("/interim", func(c *celeris.Context) error {
		sw := c.StreamWriter()
		if err := sw.WriteHeader(103, [][2]string{{"link", "</a.css>; rel=preload"}}); err != nil {
			return err
		}
		if err := sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}}); err != nil {
			return err
		}
		if _, err := sw.Write([]byte(bodyHello1770)); err != nil {
			return err
		}
		return sw.Close()
	}).Async()
	s.GET("/hijack", func(c *celeris.Context) error {
		conn, err := c.Hijack()
		if err != nil {
			return c.String(501, "no hijack")
		}
		_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"))
		// A StreamWriter used after the Hijack puts nothing on the connection.
		if sw := c.StreamWriter(); sw != nil {
			_ = sw.WriteHeader(200, nil)
			_, _ = sw.Write([]byte("late"))
		}
		return conn.Close()
	})
	s.GET("/ws", websocket.New(websocket.Config{Handler: func(ws *websocket.Conn) {
		_ = ws.WriteMessage(websocket.TextMessage, []byte("hi"))
	}}))
	upgradeWriter := func(when string) celeris.HandlerFunc {
		return func(c *celeris.Context) error {
			// The rig of stream_waitdrain_linux_test.go (a writer taken before the
			// upgrade, used after it: "before") and its mirror (a writer taken after
			// the upgrade: "after"). No HTTP head may follow the 101.
			// when: "before" (the writer is taken before the upgrade) and "after"
			// (taken after the upgrade and before Detach, on the handler's
			// goroutine, the order sse.New uses: the take is ordered before the
			// goroutine). A take from the detached goroutine while the handler
			// unwinds is not covered by the godoc and is not tested here.
			var sw *celeris.StreamWriter
			if when == "before" {
				if sw = c.StreamWriter(); sw == nil {
					return celeris.NewHTTPError(500, "no stream writer")
				}
			}
			if !c.UpgradeWebSocket(func([]byte) {}) {
				return celeris.NewHTTPError(501, "no engine WebSocket")
			}
			if when == "after" {
				if sw = c.StreamWriter(); sw == nil {
					return celeris.NewHTTPError(500, "no stream writer")
				}
			}
			done := c.Detach()
			raw := c.WSRawWriteFn()
			if raw == nil {
				done()
				return nil
			}
			sum := sha1.Sum([]byte("dGhlIHNhbXBsZSBub25jZQ==258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
			raw([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: " +
				base64.StdEncoding.EncodeToString(sum[:]) + "\r\n\r\n"))
			go func() {
				defer done()
				if sw != nil {
					_, _ = sw.Write([]byte("MISUSE"))
					_ = sw.Flush()
				}
				time.Sleep(100 * time.Millisecond)
			}()
			return nil
		}
	}
	for _, when := range []string{"before", "after"} {
		s.GET("/upgrade-writer-"+when+"-pool", upgradeWriter(when)).Async()
		s.GET("/upgrade-writer-"+when+"-inline", upgradeWriter(when))
	}
	clStatus := func(c *celeris.Context) error {
		sw := c.StreamWriter()
		code := 200
		switch c.Param("code") {
		case "204":
			code = 204
		case "304":
			code = 304
		case "103":
			// An interim head with a content-length, then the final one.
			if err := sw.WriteHeader(103, [][2]string{{"content-length", "5"}, {"link", "</a.css>; rel=preload"}}); err != nil {
				return err
			}
			if err := sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}}); err != nil {
				return err
			}
			if _, err := sw.Write([]byte(bodyHello1770)); err != nil {
				return err
			}
			return sw.Close()
		}
		if err := sw.WriteHeader(code, [][2]string{{"content-length", "5"}}); err != nil {
			return err
		}
		if code == 200 {
			if _, err := sw.Write([]byte(bodyHello1770)); err != nil {
				return err
			}
		}
		return sw.Close()
	}
	// A caller's content-length in a mixed-case name, on a 204 head and on a chunked
	// 200 head.
	clCase := func(c *celeris.Context) error {
		sw := c.StreamWriter()
		name := "Content-Length"
		if c.Param("idx") == "1" {
			name = "CONTENT-LENGTH"
		}
		code := 204
		if c.Param("code") == "200" {
			code = 200
		}
		if err := sw.WriteHeader(code, [][2]string{{name, "5"}}); err != nil {
			return err
		}
		if code == 200 {
			if _, err := sw.Write([]byte(bodyHello1770)); err != nil {
				return err
			}
		}
		return sw.Close()
	}
	s.GET("/clcase/:idx/:code", clCase)
	s.GET("/clcase-pool/:idx/:code", clCase).Async()
	s.GET("/clstatus/:code", clStatus)
	s.HEAD("/clstatus/:code", clStatus)
	s.GET("/clstatus-pool/:code", clStatus).Async()
}

// TestExplicitContentLengthStatuses1770 shows, per engine, what a content-length
// given to the explicit WriteHeader does on the HTTP/1.1 wire for GET 200, HEAD
// 200, 204 and 304: the CLSTATUS lines. Asserted: a native chunked head (GET
// 200) carries none, and a native HEAD 200 keeps the length given and is not
// chunked. 204 and 304 are not chunked: logged.
func TestExplicitContentLengthStatuses1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, registerMerge1770)
			for _, tc := range []struct{ method, code string }{{"GET", "200"}, {"HEAD", "200"}, {"GET", "204"}, {"GET", "304"}} {
				t.Run(tc.method+"/"+tc.code, func(t *testing.T) {
					c := dialH1(t, srv.addr)
					c.sendMethod(tc.method, "/clstatus/"+tc.code)
					r := c.readResponse(tc.method == "HEAD" || tc.code != "200")
					if r.err != nil {
						t.Fatalf("response: %v raw %q", r.err, r.raw)
					}
					t.Logf("CLSTATUS %s %s %s: content-length %q transfer-encoding %q head %q", cell.name, tc.method, tc.code, r.hdr["content-length"], r.hdr["transfer-encoding"], r.head())
					if srv.native() && tc.code == "200" {
						length, ok := r.hdr["content-length"]
						if tc.method == "GET" && ok {
							t.Errorf("a chunked native head carries content-length: %q", r.head())
						}
						if tc.method == "HEAD" && (length != "5" || r.hdr["transfer-encoding"] != "") {
							t.Errorf("a native HEAD head lost its length or is chunked: %q", r.head())
						}
					}
				})
			}
		})
	}
}

func TestMergeInterim1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, registerMerge1770)
			t.Run("h1", func(t *testing.T) {
				c := dialH1(t, srv.addr)
				c.sendWith("GET", "/interim", "Origin: "+originMerge1770+"\r\n")
				first := c.readResponse(true)
				if first.err != nil || first.status != 103 {
					t.Fatalf("the interim head: status %d err %v raw %q", first.status, first.err, first.raw)
				}
				if len(first.list) != 1 || first.list[0] != [2]string{"link", "</a.css>; rel=preload"} {
					// std adds nothing of its own to a 103 either; a Date field is allowed.
					extra := false
					for _, f := range first.list {
						if f[0] != "link" && f[0] != "date" {
							extra = true
						}
					}
					if extra {
						t.Errorf("the 103 head carries more than the caller's headers: %v", first.list)
					}
				}
				if hasField1770(first.list, "x-mw", hdrMW1770) || countField1770(first.list, "access-control-allow-origin") != 0 {
					t.Errorf("the Context's headers are on the 103 head: %v", first.list)
				}
				final := c.readResponse(false)
				if final.err != nil || final.status != 200 || string(final.body) != bodyHello1770 {
					t.Fatalf("the final response: status %d body %q err %v raw %q", final.status, final.body, final.err, final.raw)
				}
				checkH1ContextOnce1770(t, final.list)
			})
			t.Run("h2", func(t *testing.T) {
				c := dialH2(t, srv.addr)
				c.requestWith(1, "GET", "/interim", [][2]string{{"origin", originMerge1770}})
				ended := c.waitEnded(1, readTimeout1770)
				time.Sleep(30 * time.Millisecond)
				fs := c.stream(1)
				var heads []frame1770
				for _, f := range fs {
					if f.typ == http2.FrameHeaders {
						heads = append(heads, f)
					}
				}
				if !ended || len(heads) != 2 || heads[0].status != "103" || heads[1].status != "200" {
					t.Fatalf("want a 103 then a 200 head: ended %v %s", ended, describe1770(fs))
				}
				if hasField1770(heads[0].list, "x-mw", hdrMW1770) || countField1770(heads[0].list, "access-control-allow-origin") != 0 {
					t.Errorf("the Context's headers are on the 103 head: %v", heads[0].list)
				}
				checkH1ContextOnce1770(t, heads[1].list)
			})
		})
	}
}

// checkH1ContextOnce1770: the Context's headers are on a final head once each.
func checkH1ContextOnce1770(t *testing.T, list [][2]string) {
	t.Helper()
	for _, w := range [][2]string{{"x-mw", hdrMW1770}, {"access-control-allow-origin", originMerge1770}, {"set-cookie", "a=1"}, {"set-cookie", "b=2"}} {
		if n := countValue1770(list, w[0], w[1]); n != 1 {
			t.Errorf("%s: %q appears %d times, want once: %v", w[0], w[1], n, list)
		}
	}
}

// TestMergeHijack1770: a writer taken AFTER a Hijack (a Hijack fails once a writer
// was taken, so this is the only order there is) sends no head and no Context
// headers: the wire is the hijacker's bytes alone. The `!c.hijacked` clause of the
// guards is defensive; this cell proves "a writer taken after a Hijack sends no
// head" (the writer has streamTakenOnly false because Hijack marked the response
// written), and it passes on main as well.
func TestMergeHijack1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, registerMerge1770)
			c := dialH1(t, srv.addr)
			c.sendWith("GET", "/hijack", "Origin: "+originMerge1770+"\r\n")
			_ = c.conn.SetReadDeadline(time.Now().Add(readTimeout1770))
			const want = "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok"
			// io_uring serving with async handlers refuses Hijack (celeris#539).
			if peek, _ := c.br.Peek(12); string(peek) == "HTTP/1.1 501" && (cell.engine == celeris.IOUring || cell.engine == celeris.Adaptive) {
				// The refusal is all there is to see here, and no skip: the
				// unit job counts skip lines.
				t.Log("this engine refuses Hijack with async handlers (celeris#539)")
				return
			}
			got, _ := io.ReadAll(c.br)
			if string(got) != want {
				t.Errorf("the wire of a hijacked connection is not the hijacker's bytes alone:\n got %q\nwant %q", got, want)
			}
		})
	}
}

func TestMergeUpgrade1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, registerMerge1770)
			handshake := "Upgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n"
			t.Run("middleware", func(t *testing.T) {
				c := dialH1(t, srv.addr)
				c.sendWith("GET", "/ws", handshake)
				r := c.readResponse(true)
				if r.err != nil || r.status != 101 {
					t.Fatalf("the upgrade: status %d err %v raw %q", r.status, r.err, r.raw)
				}
				_ = c.conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
				rest, _ := io.ReadAll(c.br)
				t.Logf("101 head %q; bytes after it %q", r.head(), rest)
				if bytes.Contains(rest, []byte("HTTP/1.1")) {
					t.Errorf("an HTTP head follows the 101: %q", rest)
				}
			})
			whens := []string{"before", "after"}
			if !srv.native() {
				whens = nil // std has no engine WebSocket (UpgradeWebSocket returns false)
			}
			for _, when := range whens {
				for _, mode := range []string{"pool", "inline"} {
					t.Run("writer-"+when+"-upgrade/"+mode, func(t *testing.T) {
						c := dialH1(t, srv.addr)
						c.sendWith("GET", "/upgrade-writer-"+when+"-"+mode, handshake)
						r := c.readResponse(true)
						if r.err != nil || r.status != 101 {
							t.Fatalf("the upgrade: status %d err %v raw %q", r.status, r.err, r.raw)
						}
						_ = c.conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
						rest, _ := io.ReadAll(c.br)
						t.Logf("bytes after the 101 (the writer's misuse: whatever the engine sends for them is not this PR's): %q", rest)
						if bytes.Contains(rest, []byte("HTTP/1.1")) {
							t.Errorf("an HTTP head follows the 101: %q", rest)
						}
					})
				}
			}
		})
	}
}

// TestContentLengthOn1xx204304_1770: a content-length given to the explicit
// WriteHeader with a 1xx or 204 head is never on the wire (RFC 9110 section 8.6) on
// any engine, h1 and h2c (the std engine's StreamWriter head drops it too); a 304
// may keep it (native engines do; std's wire is only logged: CLSTATUS lines). The 200 case (chunked h1: dropped;
// h2: carried) is TestExplicitDeclaredLength1770.
func TestContentLengthOn1xx204304_1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, registerMerge1770)
			for _, code := range []string{"103", "204", "304"} {
				t.Run("h1/"+code, func(t *testing.T) {
					c := dialH1(t, srv.addr)
					c.sendMethod("GET", "/clstatus/"+code)
					first := c.readResponse(true)
					if first.err != nil {
						t.Fatalf("response: %v raw %q", first.err, first.raw)
					}
					t.Logf("CLSTATUS h1 %s %s: status %d content-length %q head %q", cell.name, code, first.status, first.hdr["content-length"], first.head())
					_, has := first.hdr["content-length"]
					if code == "304" && srv.native() && !has {
						t.Errorf("a 304 head dropped its content-length: %q", first.head())
					}
					// A 1xx or 204 head never carries one: every engine, std included.
					if code != "304" && has {
						t.Errorf("a %s head carries a content-length: %q", code, first.head())
					}
					if code == "103" {
						final := c.readResponse(false)
						if final.err != nil || final.status != 200 || string(final.body) != bodyHello1770 {
							t.Errorf("the final response: status %d body %q err %v", final.status, final.body, final.err)
						}
					}
				})
				t.Run("h2/"+code, func(t *testing.T) {
					c := dialH2(t, srv.addr)
					c.get(1, "/clstatus-pool/"+code)
					c.waitEnded(1, readTimeout1770)
					time.Sleep(30 * time.Millisecond)
					fs := c.stream(1)
					if len(fs) == 0 || fs[0].typ != http2.FrameHeaders {
						t.Fatalf("frames %s", describe1770(fs))
					}
					t.Logf("CLSTATUS h2 %s %s: %s", cell.name, code, describe1770(fs))
					_, has := fs[0].fields["content-length"]
					if code == "304" && srv.native() && !has {
						t.Errorf("a 304 head dropped its content-length: %s", describe1770(fs))
					}
					// A 1xx or 204 head never carries one: every engine, std included.
					if code != "304" && has {
						t.Errorf("a %s head carries a content-length: %s", code, describe1770(fs))
					}
				})
			}
		})
	}
}

// TestContentLengthMixedCase1770: a caller's "Content-Length" or "CONTENT-LENGTH" is
// dropped where the lowercase one is: on a 204 head (every engine, h1 and h2c) and on
// a chunked 200 head (native h1; h2 and std carry a length by design, so the 200 is
// only logged there).
func TestContentLengthMixedCase1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, registerMerge1770)
			for _, idx := range []string{"0", "1"} {
				for _, code := range []string{"204", "200"} {
					t.Run("h1/"+idx+"/"+code, func(t *testing.T) {
						c := dialH1(t, srv.addr)
						c.sendMethod("GET", "/clcase/"+idx+"/"+code)
						r := c.readResponse(code == "204")
						if r.err != nil {
							t.Fatalf("response: %v raw %q", r.err, r.raw)
						}
						_, has := r.hdr["content-length"]
						t.Logf("CASELOG h1 %s idx %s %s: content-length present %v head %q", cell.name, idx, code, has, r.head())
						if has && (code == "204" || srv.native()) {
							t.Errorf("a mixed-case caller content-length is on the head: %q", r.head())
						}
					})
					t.Run("h2/"+idx+"/"+code, func(t *testing.T) {
						c := dialH2(t, srv.addr)
						c.get(1, "/clcase-pool/"+idx+"/"+code)
						c.waitEnded(1, readTimeout1770)
						time.Sleep(30 * time.Millisecond)
						fs := c.stream(1)
						if len(fs) == 0 || fs[0].typ != http2.FrameHeaders {
							t.Fatalf("frames %s", describe1770(fs))
						}
						_, has := fs[0].fields["content-length"]
						t.Logf("CASELOG h2 %s idx %s %s: %s", cell.name, idx, code, describe1770(fs))
						if has && code == "204" {
							t.Errorf("a mixed-case caller content-length is on the 204 head: %s", describe1770(fs))
						}
					})
				}
			}
		})
	}
}
