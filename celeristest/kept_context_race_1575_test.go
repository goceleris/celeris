//go:build race || validation

package celeristest_test

// celeris#1575: what a user's race build gets. This package's tests run as a
// user's do: nothing in them sets the module's test-only seam
// (testhooks.ReuseContexts), so a Context is never reused, and any method
// called on it after its handler returned panics, naming the method.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/internal/testhooks"
)

func kept1575Message(method string) string {
	return "celeris: Context." + method + " called after its handler returned; a Context is valid only until its handler returns: call Detach() before returning to keep writing, or Copy() to keep reading"
}

// kept1575Call calls fn and returns what it panicked with, or "" when it
// returned.
func kept1575Call(fn func()) (msg string) {
	defer func() {
		if p := recover(); p != nil {
			msg = fmt.Sprint(p)
		}
	}()
	fn()
	return ""
}

func TestTheSeamDefaultsToNoReuse1575(t *testing.T) {
	if testhooks.ReuseContexts.Load() {
		t.Fatal("testhooks.ReuseContexts is set in celeristest's tests: they must run as a user's race build does")
	}
}

// Every exported method of a released Context panics, with the message that
// names it; Copy is one of them. The arguments are zero values: the check is
// the first statement of every method, so none of them is used.
func TestEveryContextMethodPanicsAfterItsRelease1575(t *testing.T) {
	ct := reflect.TypeFor[*celeris.Context]()
	if n := ct.NumMethod(); n < 119 {
		t.Fatalf("*Context has %d exported methods, want at least 119 (118 and Copy)", n)
	}
	// EngineSupportsAsyncDetach answers false for a nil Context, check or not.
	var nilCtx *celeris.Context
	if msg := kept1575Call(func() {
		if nilCtx.EngineSupportsAsyncDetach() {
			t.Error("EngineSupportsAsyncDetach on a nil Context = true")
		}
	}); msg != "" {
		t.Fatalf("EngineSupportsAsyncDetach on a nil Context panicked: %s", msg)
	}
	c, _ := celeristest.NewContext("GET", "/kept?q=1", celeristest.WithHeader("x-v", "1"))
	if msg := kept1575Call(func() { _ = c.Header("x-v") }); msg != "" {
		t.Fatalf("a call before the release panicked: %s", msg)
	}
	celeristest.ReleaseContext(c)
	celeristest.ReleaseContext(c) // a second release does nothing
	for i := range ct.NumMethod() {
		m := ct.Method(i)
		ft := m.Type
		args := []reflect.Value{reflect.ValueOf(c)}
		for j := 1; j < ft.NumIn(); j++ {
			if ft.IsVariadic() && j == ft.NumIn()-1 {
				break
			}
			args = append(args, reflect.Zero(ft.In(j)))
		}
		msg := kept1575Call(func() { m.Func.Call(args) })
		if want := kept1575Message(m.Name); msg != want {
			t.Errorf("%s after the release: panic %q, want %q", m.Name, msg, want)
		}
	}
}

// A detached Context is exempt until its release, which the engine makes only
// after done is called (and the handler has returned): its methods work after
// Detach; once done was called and the Context released, they panic.
func TestADetachedContextIsRetiredOnlyAtItsRelease1575(t *testing.T) {
	c, _ := celeristest.NewContext("GET", "/sse", celeristest.WithHeader("x-v", "kept"))
	done := c.Detach()
	if msg := kept1575Call(func() {
		if v := c.Header("x-v"); v != "kept" {
			t.Errorf("Header after Detach = %q", v)
		}
	}); msg != "" {
		t.Fatalf("a detached Context panicked before done: %s", msg)
	}
	done()
	celeristest.ReleaseContext(c)
	if msg, want := kept1575Call(func() { _ = c.Header("x-v") }), kept1575Message("Header"); msg != want {
		t.Fatalf("Header after done and the release: panic %q, want %q", msg, want)
	}
}

// The release runs the OnRelease functions before it retires the Context: they
// still read the request (its own written flag included), with no panic.
func TestReleaseFunctionsRunBeforeTheRetirement1575(t *testing.T) {
	c, _ := celeristest.NewContext("POST", "/hook", celeristest.WithHeader("x-v", "h"))
	var written bool
	var method, hdr, msg string
	c.OnRelease(func() {
		msg = kept1575Call(func() { written, method, hdr = c.IsWritten(), c.Method(), c.Header("x-v") })
	})
	if err := c.String(200, "ok"); err != nil {
		t.Fatal(err)
	}
	celeristest.ReleaseContext(c)
	if msg != "" || !written || method != "POST" || hdr != "h" {
		t.Fatalf("in OnRelease: panic %q, IsWritten %v, Method %q, Header %q; want no panic, true, POST, h", msg, written, method, hdr)
	}
	if msg, want := kept1575Call(func() { _ = c.IsWritten() }), kept1575Message("IsWritten"); msg != want {
		t.Fatalf("IsWritten after the release: panic %q, want %q", msg, want)
	}
}

type kept1575Engine struct {
	name string
	eng  celeris.EngineType
}

func kept1575Engines() []kept1575Engine {
	es := []kept1575Engine{{"std", celeris.Std}}
	if runtime.GOOS == "linux" {
		es = append(es, kept1575Engine{"epoll", celeris.Epoll}, kept1575Engine{"iouring", celeris.IOUring},
			kept1575Engine{"adaptive", celeris.Adaptive})
	}
	return es
}

// kept1575Start starts e with the test's routes and returns its address. An
// io_uring or Adaptive engine that cannot start here skips, or fails under
// CELERIS_REQUIRE_IOURING_WORKERS=1; epoll and std must start.
func kept1575Start(t *testing.T, e kept1575Engine, routes func(*celeris.Server)) string {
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

// On every engine, under -race: request 1's handler hands its Context to a
// goroutine and returns; request 2 on the same keep-alive connection gets a new
// Context and is answered exactly; then the goroutine's calls on request 1's
// Context panic with the message, a Copy included. On the native engines the
// same connection's requests shared one Context before (celeris#1598's probe).
func TestARaceBuildNeverReusesAContext1575(t *testing.T) {
	for _, e := range kept1575Engines() {
		t.Run(e.name, func(t *testing.T) {
			kept := make(chan *celeris.Context, 1)
			ptr := make(chan string, 2)
			addr := kept1575Start(t, e, func(s *celeris.Server) {
				s.GET("/k/:id", func(c *celeris.Context) error {
					ptr <- fmt.Sprintf("%p", c)
					if c.Param("id") == "1" {
						kept <- c
					}
					return c.String(200, "ok %s %s", c.Param("id"), c.Header("x-v"))
				})
			})
			conn, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			br := bufio.NewReader(conn)
			get := func(id string) string {
				t.Helper()
				if _, err := fmt.Fprintf(conn, "GET /k/%s HTTP/1.1\r\nHost: k\r\nX-V: v%s\r\n\r\n", id, id); err != nil {
					t.Fatal(err)
				}
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = resp.Body.Close() }()
				b, _ := io.ReadAll(resp.Body)
				return fmt.Sprintf("%d %s", resp.StatusCode, b)
			}
			if got := get("1"); got != "200 ok 1 v1" {
				t.Fatalf("request 1: %q", got)
			}
			c1 := <-kept
			p1 := <-ptr
			// Request 2's handler runs after request 1's release on this
			// connection, and the channel orders it before the calls below.
			if got := get("2"); got != "200 ok 2 v2" {
				t.Fatalf("request 2: %q, want \"200 ok 2 v2\"", got)
			}
			if p2 := <-ptr; p2 == p1 {
				t.Fatalf("request 2 got request 1's Context %s: a race build reused it", p1)
			}
			res := make(chan []string, 1)
			go func() {
				var bad []string
				for name, call := range map[string]func(){
					"Header": func() { _ = c1.Header("x-v") },
					"Blob":   func() { _ = c1.Blob(200, "text/plain", []byte("late")) },
					"Copy":   func() { _ = c1.Copy() },
					"Param":  func() { _ = c1.Param("id") },
				} {
					if msg, want := kept1575Call(call), kept1575Message(name); msg != want {
						bad = append(bad, fmt.Sprintf("%s: panic %q, want %q", name, msg, want))
					}
				}
				res <- bad
			}()
			for _, b := range <-res {
				t.Error(b)
			}
			// The connection still answers, and the late calls sent nothing.
			if got := get("3"); got != "200 ok 3 v3" {
				t.Fatalf("request 3: %q", got)
			}
			<-ptr
			_ = conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
			if extra, _ := br.Peek(1); len(extra) > 0 {
				t.Fatalf("bytes after request 3's response: %q", strings.TrimSpace(string(extra)))
			}
		})
	}
}
