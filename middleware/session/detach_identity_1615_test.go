package session

// celeris#1615 (and the round 2 question of celeris#1575): a handler Detaches and hands its Context
// to a goroutine, which reads its session 200 ms after the handler returned,
// while requests of other identities run on the same server and draw the
// session pools. The session goes back to its pool when the Context is
// released (returnToPool, an OnRelease function); the router releases a
// detached Context only after done, and ToHandler must do the same. The
// goroutine must read its own identity every time.

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

type detach1615Mount struct {
	name  string
	eng   celeris.EngineType
	toStd bool // mounted with celeris.ToHandler under net/http
	// late: the goroutine may write the response after the handler returned.
	// Not on the std engine's router (EngineSupportsAsyncDetach is false
	// there: a handler that writes from a goroutine waits for it before
	// returning); there the goroutine only reads, and the client gets the
	// empty answer net/http sends.
	late bool
}

func detach1615Mounts() []detach1615Mount {
	ms := []detach1615Mount{{"std", celeris.Std, false, false}, {"tohandler", 0, true, true}}
	if runtime.GOOS == "linux" {
		ms = append(ms, detach1615Mount{"epoll", celeris.Epoll, false, true})
	}
	return ms
}

// detach1615Serve mounts mw then inner on GET /detach and GET /busy, as a
// celeris server or through ToHandler, and returns the base URL.
func detach1615Serve(t *testing.T, m detach1615Mount, mw celeris.HandlerFunc, detach, busy celeris.HandlerFunc) string {
	t.Helper()
	if m.toStd {
		mux := http.NewServeMux()
		for path, h := range map[string]celeris.HandlerFunc{"/detach": detach, "/busy": busy} {
			inner := h
			mux.Handle(path, celeris.ToHandler(func(c *celeris.Context) error {
				// ToHandler runs one HandlerFunc: the middleware first, then
				// the handler, on the same Context.
				if err := mw(c); err != nil {
					return err
				}
				return inner(c)
			}))
		}
		srv := httptest.NewServer(mux)
		t.Cleanup(srv.Close)
		return srv.URL
	}
	s := celeris.New(celeris.Config{Engine: m.eng, Protocol: celeris.HTTP1, Addr: "127.0.0.1:0",
		ShutdownTimeout: 5 * time.Second, Workers: 2})
	s.GET("/detach", mw, detach)
	s.GET("/busy", mw, busy)
	ctx, cancel := context.WithCancel(context.Background())
	sdone := make(chan error, 1)
	stopped := false
	go func() { sdone <- s.StartWithContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		if !stopped {
			select {
			case err := <-sdone:
				_ = err // the server's end after its context ended
			case <-time.After(20 * time.Second):
				t.Error("the server did not stop within 20 s")
			}
		}
	})
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-sdone:
			stopped = true
			if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" || m.eng == celeris.Std || m.eng == celeris.Epoll {
				t.Fatalf("%s did not start: %v", m.name, err)
			}
			t.Skipf("%s did not start: %v", m.name, err)
		default:
		}
		if a := s.Addr(); a != nil {
			return "http://" + a.String()
		}
	}
	t.Fatal("no listener within 15 s")
	return ""
}

// detach1615Get sends GET url with header k: v and returns the status and body.
func detach1615Get(client *http.Client, url, k, v string) (int, string, error) {
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set(k, v)
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}

// detach1615Run runs `kept` detached requests (identity "keep-NN") while
// `churn` goroutines send requests of other identities ("busy-NN"), and
// returns, for each kept request, what its goroutine read and what its client
// received.
func detach1615Run(t *testing.T, base string, late bool, reports <-chan detach1615Report, header func(id string) (string, string)) {
	t.Helper()
	const kept, churn = 6, 4
	client := &http.Client{Timeout: 10 * time.Second}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := range churn {
		wg.Go(func() {
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				id := fmt.Sprintf("busy-%02d", (i*7+n)%50)
				k, v := header(id)
				_, _, _ = detach1615Get(client, base+"/busy", k, v)
			}
		})
	}
	type res struct{ id, body string }
	out := make(chan res, kept)
	for i := range kept {
		go func() {
			id := fmt.Sprintf("keep-%02d", i)
			k, v := header(id)
			_, body, err := detach1615Get(client, base+"/detach", k, v)
			if err != nil {
				body = "client error: " + err.Error()
			}
			out <- res{id, body}
		}()
	}
	for range kept {
		select {
		case r := <-reports:
			switch {
			case r.got == r.want:
			case strings.HasPrefix(r.got, "keep-") || strings.HasPrefix(r.got, "busy-"):
				t.Errorf("a detached goroutine read %q 200 ms after its handler returned; its handler had read %q: ANOTHER IDENTITY'S VALUE", r.got, r.want)
			default:
				t.Errorf("a detached goroutine read %q 200 ms after its handler returned; its handler had read %q", r.got, r.want)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("a detached goroutine did not report within 10 s")
		}
	}
	for range kept {
		r := <-out
		if want := "read " + r.id; late && r.body != want {
			t.Errorf("%s: the client received %q, want %q", r.id, r.body, want)
		}
	}
	close(stop)
	wg.Wait()
}

type detach1615Report struct{ want, got string }

// detach1615Handler reads its identity, detaches, and its goroutine reads it
// again 200 ms after the handler returned, reports both on reports, writes
// "read <value>" and calls done.
func detach1615Handler(late bool, read func(c *celeris.Context) string, reports chan<- detach1615Report) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		want := strings.Clone(read(c))
		done := c.Detach()
		sw := c.StreamWriter()
		go func() {
			defer done()
			time.Sleep(200 * time.Millisecond)
			var got string
			func() {
				defer func() {
					if p := recover(); p != nil {
						got = fmt.Sprintf("panic: %v", p)
					}
				}()
				got = strings.Clone(read(c))
			}()
			reports <- detach1615Report{want, got}
			if !late {
				return
			}
			if sw == nil {
				reports <- detach1615Report{"a StreamWriter", "nil"}
				return
			}
			_ = sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}})
			_, _ = sw.Write([]byte("read " + got))
			_ = sw.Close()
		}()
		return nil
	}
}

func TestDetachedGoroutineReadsItsOwnSession1615(t *testing.T) {
	kv := NewMemoryStore()
	mw := New(Config{Store: kv, Extractor: HeaderExtractor("x-session")})
	// One session per identity, made through a celeris server on the same
	// store; the mounts under test then load it by its ID.
	login := celeris.New(celeris.Config{Engine: celeris.Std, Protocol: celeris.HTTP1, Addr: "127.0.0.1:0"})
	login.GET("/login", mw, func(c *celeris.Context) error {
		s := FromContext(c)
		s.Set("user", c.Header("x-id"))
		return c.String(200, "%s", s.ID())
	})
	lctx, lcancel := context.WithCancel(context.Background())
	ldone := make(chan error, 1)
	go func() { ldone <- login.StartWithContext(lctx) }()
	defer func() {
		lcancel()
		if err := <-ldone; err != nil {
			t.Logf("login server: %v", err)
		}
	}()
	for deadline := time.Now().Add(15 * time.Second); login.Addr() == nil; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the login server has no listener within 15 s")
		}
	}
	client := &http.Client{Timeout: 10 * time.Second}
	ids := map[string]string{}
	var mu sync.Mutex
	header := func(id string) (string, string) {
		mu.Lock()
		defer mu.Unlock()
		sid, ok := ids[id]
		if !ok {
			code, body, err := detach1615Get(client, "http://"+login.Addr().String()+"/login", "x-id", id)
			if err != nil || code != 200 {
				t.Errorf("login %s: %d %v", id, code, err)
			}
			sid = body
			ids[id] = sid
		}
		return "x-session", sid
	}
	read := func(c *celeris.Context) string {
		s := FromContext(c)
		if s == nil {
			return "no session"
		}
		return s.GetString("user")
	}
	busy := func(c *celeris.Context) error {
		// A handler that takes a while: the pools' objects are in use by
		// other identities most of the time.
		time.Sleep(20 * time.Millisecond)
		return c.String(200, "%s", read(c))
	}
	for _, m := range detach1615Mounts() {
		t.Run(m.name, func(t *testing.T) {
			reports := make(chan detach1615Report, 16)
			base := detach1615Serve(t, m, mw, detach1615Handler(m.late, read, reports), busy)
			detach1615Run(t, base, m.late, reports, header)
		})
	}
}
