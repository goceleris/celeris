package celeris_test

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
	"testing"
	"time"
	"unsafe"

	"github.com/goceleris/celeris"
)

type copy1575Engine struct {
	name string
	eng  celeris.EngineType
}

// copy1575Engines: std everywhere; on Linux the native engines too.
func copy1575Engines() []copy1575Engine {
	es := []copy1575Engine{{"std", celeris.Std}}
	if runtime.GOOS == "linux" {
		es = append(es, copy1575Engine{"epoll", celeris.Epoll}, copy1575Engine{"iouring", celeris.IOUring},
			copy1575Engine{"adaptive", celeris.Adaptive})
	}
	return es
}

// copy1575Start starts e with the test's routes and returns its address. An
// io_uring or Adaptive engine that cannot start here skips, or fails under
// CELERIS_REQUIRE_IOURING_WORKERS=1; epoll and std must start.
func copy1575Start(t *testing.T, e copy1575Engine, routes func(*celeris.Server)) string {
	t.Helper()
	s := celeris.New(celeris.Config{Engine: e.eng, Protocol: celeris.HTTP1, Addr: "127.0.0.1:0",
		ShutdownTimeout: 5 * time.Second, Workers: 2})
	routes(s)
	ctx, cancel := context.WithCancel(context.Background())
	sdone := make(chan error, 1)
	stopped := false
	go func() { sdone <- s.StartWithContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		if stopped {
			return
		}
		select {
		case <-sdone:
		case <-time.After(20 * time.Second):
			t.Error("the server did not stop within 20 s of its context ending")
		}
	})
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-sdone:
			stopped = true
			if e.eng == celeris.Epoll || e.eng == celeris.Std || os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
				t.Fatalf("%s engine did not start: %v", e.name, err)
			}
			t.Skipf("%s engine did not start here: %v", e.name, err)
		default:
		}
		if a := s.Addr(); a != nil {
			return a.String()
		}
	}
	t.Fatal("no listener within 15 s")
	return ""
}

// copy1575Req is one request's values. Request 2's have the lengths of request
// 1's, so on the native engines its bytes land where request 1's were in the
// connection's receive buffer.
type copy1575Req struct{ id, q, v, ck string }

type copy1575Got struct {
	ctx   string // the Context's address
	copy  *celeris.RequestCopy
	views [][2]uintptr // the Context's own strings: start and end of each
}

func copy1575View(s string) [2]uintptr {
	p := uintptr(unsafe.Pointer(unsafe.StringData(s)))
	return [2]uintptr{p, p + uintptr(len(s))}
}

// celeris#1575, on every engine, under -race: a handler takes a Copy and hands
// it to a goroutine; the connection serves a second request, of other values
// with the same lengths, on the same Context (asserted on the native engines,
// which cache it on the connection); only then does the goroutine read the
// copy. It must hold request 1's values exactly, and none of its strings may
// point into a string request 1's Context handed out (on the native engines,
// views of the connection's receive buffer).
func TestCopyKeptPastTheHandlerHoldsItsRequest1575(t *testing.T) {
	const rounds = 5
	for _, e := range copy1575Engines() {
		t.Run(e.name, func(t *testing.T) {
			got := make(chan copy1575Got, 2)
			addr := copy1575Start(t, e, func(s *celeris.Server) {
				s.GET("/c/:id", func(c *celeris.Context) error {
					c.Set("hdr", c.Header("x-v"))
					c.SetString("param", c.Param("id"))
					c.SetRequestID(c.Query("q"))
					g := copy1575Got{ctx: fmt.Sprintf("%p", c), copy: c.Copy()}
					for _, s := range []string{c.Path(), c.RawQuery(), c.Header("x-v"), c.Header("cookie"), c.Param("id"), c.Query("q")} {
						g.views = append(g.views, copy1575View(s))
					}
					got <- g
					return c.String(200, "ok %s", c.Param("id"))
				})
			})
			reused := 0
			for round := range rounds {
				conn, err := net.Dial("tcp", addr)
				if err != nil {
					t.Fatal(err)
				}
				br := bufio.NewReader(conn)
				r1 := copy1575Req{"AAAA", "aaaa", "va-a", "ck-a"}
				r2 := copy1575Req{"BBBB", "bbbb", "vb-b", "ck-b"}
				do := func(r copy1575Req) copy1575Got {
					t.Helper()
					if _, err := fmt.Fprintf(conn, "GET /c/%s?q=%s HTTP/1.1\r\nHost: copy.test\r\nX-V: %s\r\nCookie: k=%s\r\n\r\n", r.id, r.q, r.v, r.ck); err != nil {
						t.Fatalf("round %d: %v", round, err)
					}
					resp, err := http.ReadResponse(br, nil)
					if err != nil {
						t.Fatalf("round %d: %v", round, err)
					}
					_ = resp.Body.Close()
					select {
					case g := <-got:
						return g
					case <-time.After(5 * time.Second):
						t.Fatalf("round %d: the handler did not report", round)
					}
					return copy1575Got{}
				}
				g1 := do(r1)
				// The goroutine that keeps the copy reads it only after request
				// 2 was served on the same connection.
				g2 := do(r2)
				_ = conn.Close()
				if g1.ctx == g2.ctx {
					reused++
				} else if e.eng != celeris.Std {
					t.Errorf("round %d: request 2 got another Context (%s, %s): the connection's cached Context was not reused, so the test proves nothing here", round, g1.ctx, g2.ctx)
				}
				done := make(chan []string, 1)
				go func() {
					c := g1.copy
					var bad []string
					want := map[string]string{
						"Method": "GET", "Path": "/c/" + r1.id, "FullPath": "/c/:id", "RawQuery": "q=" + r1.q,
						"Query": r1.q, "Param": r1.id, "Header": r1.v, "Cookie": r1.ck, "RequestID": r1.q,
						"Get hdr": r1.v, "Get param": r1.id, "Host": "copy.test", "Scheme": "http", "ClientIP": "127.0.0.1",
					}
					ck, _ := c.Cookie("k")
					hdr, _ := c.Get("hdr")
					param, _ := c.Get("param")
					have := map[string]string{
						"Method": c.Method(), "Path": c.Path(), "FullPath": c.FullPath(), "RawQuery": c.RawQuery(),
						"Query": c.Query("q"), "Param": c.Param("id"), "Header": c.Header("X-V"), "Cookie": ck,
						"RequestID": c.RequestID(), "Get hdr": fmt.Sprint(hdr), "Get param": fmt.Sprint(param),
						"Host": c.Host(), "Scheme": c.Scheme(), "ClientIP": c.ClientIP(),
					}
					for k, v := range want {
						if have[k] != v {
							bad = append(bad, fmt.Sprintf("%s = %q, want %q", k, have[k], v))
						}
					}
					if qv := c.QueryValues("q"); !slices.Equal(qv, []string{r1.q}) {
						bad = append(bad, fmt.Sprintf("QueryValues = %q", qv))
					}
					if c.Context() == nil {
						bad = append(bad, "Context() is nil")
					}
					// No string of the copy overlaps a string request 1's
					// Context handed out.
					for _, s := range copy1575Strings(c) {
						if s == "" {
							continue
						}
						v := copy1575View(s)
						for _, w := range g1.views {
							if v[0] < w[1] && w[0] < v[1] {
								bad = append(bad, fmt.Sprintf("the copy's %q overlaps the Context's own string at %#x", s, w[0]))
							}
						}
					}
					done <- bad
				}()
				for _, b := range <-done {
					t.Errorf("round %d: %s", round, b)
				}
			}
			t.Logf("%s: request 2 reused request 1's Context in %d of %d rounds", e.name, reused, rounds)
		})
	}
}

// copy1575Strings returns every string a RequestCopy holds.
func copy1575Strings(r *celeris.RequestCopy) []string {
	out := []string{r.Method(), r.Path(), r.FullPath(), r.RawQuery(), r.RequestID(), r.ClientIP(), r.Scheme(), r.Host()}
	for _, h := range r.Headers() {
		out = append(out, h[0], h[1])
	}
	for _, p := range r.Params() {
		out = append(out, p.Key, p.Value)
	}
	for k, v := range r.Keys() {
		out = append(out, k)
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
