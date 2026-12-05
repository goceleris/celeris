package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/store"
)

// The session middleware promises, with Config.WriteBehind false, that the
// store holds the session before any byte of the response that carries its
// cookie can reach the client. These tests hold it to that on every engine and
// protocol, for every way a handler can answer: a store that takes a fixed time
// to write, and a client that looks at the store the moment it has the
// response headers.

// leakStore wraps a KV whose Set takes delay and records which keys the write
// has completed for, so a test can ask whether the store holds a session at the
// moment a response arrives.
type leakStore struct {
	store.KV
	delay time.Duration

	mu   sync.Mutex
	done map[string]bool
	fail atomic.Bool
}

func newLeakStore(delay time.Duration) *leakStore {
	return &leakStore{KV: NewMemoryStore(), delay: delay, done: map[string]bool{}}
}

func (s *leakStore) Set(ctx context.Context, key string, value []byte, ttl time.Duration) error {
	time.Sleep(s.delay)
	if s.fail.Load() {
		return errors.New("store down")
	}
	if err := s.KV.Set(ctx, key, value, ttl); err != nil {
		return err
	}
	s.mu.Lock()
	s.done[key] = true
	s.mu.Unlock()
	return nil
}

func (s *leakStore) has(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.done[key]
}

// Ways a handler answers. Each sets a session value first.
const (
	respString    = "string"    // c.String
	respBlobLarge = "bloblarge" // c.Blob of 64 KiB: past the native engines' zero-copy threshold
	respNoContent = "nocontent" // c.NoContent
	respRedirect  = "redirect"  // c.Redirect
	respStream    = "stream"    // StreamWriter: WriteHeader, Write, Flush, then more
	respDetach    = "detach"    // Detach, then a goroutine answers through the StreamWriter
	respDetachSet = "detachset" // Detach, then the goroutine sets a value and answers
	respFile      = "file"      // c.File of a 256 KiB file
)

var allResponseKinds = []string{respString, respBlobLarge, respNoContent, respRedirect, respStream, respDetach, respDetachSet, respFile}

// streamHeaders is what a StreamWriter's headers are made of: the response
// headers set so far (the session cookie among them) and a content type. A
// StreamWriter sends the headers it is given, as the sse middleware does.
func streamHeaders(c *celeris.Context) [][2]string {
	return append([][2]string{{"content-type", "text/plain"}}, c.ResponseHeaders()...)
}

// matrixHandler returns the handler for one response kind. join says whether a
// detached handler waits for its goroutine before it returns: it must on
// HTTP/2 (the stream ends with the handler) and on the std engine (net/http
// ends the response when ServeHTTP returns); only HTTP/1.1 on the native
// engines lets the handler return first.
func matrixHandler(kind string, join bool, filePath string) celeris.HandlerFunc {
	big := make([]byte, 64<<10)
	return func(c *celeris.Context) error {
		se := FromContext(c)
		se.Set("seen", se.GetString("seen")+".")
		switch kind {
		case respString:
			return c.String(200, "ok")
		case respBlobLarge:
			return c.Blob(200, "application/octet-stream", big)
		case respNoContent:
			return c.NoContent(204)
		case respRedirect:
			return c.Redirect(302, "/peek")
		case respStream:
			sw := c.StreamWriter()
			if sw == nil {
				return c.String(500, "no stream writer")
			}
			if err := sw.WriteHeader(200, streamHeaders(c)); err != nil {
				return err
			}
			if _, err := sw.Write([]byte("a")); err != nil {
				return err
			}
			_ = sw.Flush()
			time.Sleep(50 * time.Millisecond)
			if _, err := sw.Write([]byte("b")); err != nil {
				return err
			}
			return sw.Close()
		case respDetach, respDetachSet:
			// As the sse middleware does: take the writer, then detach, then
			// hand the writer to the goroutine.
			sw := c.StreamWriter()
			if sw == nil {
				return c.String(500, "no stream writer")
			}
			done := c.Detach()
			fin := make(chan struct{})
			go func() {
				defer close(fin)
				defer done()
				time.Sleep(20 * time.Millisecond)
				if kind == respDetachSet {
					se.Set("late", "1")
				}
				if err := sw.WriteHeader(200, streamHeaders(c)); err != nil {
					return
				}
				_, _ = sw.Write([]byte("ok"))
				_ = sw.Flush()
				_ = sw.Close()
			}()
			if join {
				<-fin
			}
			return nil
		case respFile:
			return c.File(filePath)
		}
		return c.String(500, "unknown kind")
	}
}

// matrixEngines lists the engines to run: Std everywhere, the native ones and
// Adaptive on Linux.
func matrixEngines() []celeris.EngineType {
	out := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		out = append(out, celeris.Epoll, celeris.IOUring, celeris.Adaptive)
	}
	return out
}

func engineName(e celeris.EngineType) string { return e.String() }

// startServerWith boots a real server on engine with cfg's protocol and the
// given setup, retrying and skipping as startLoginServer does, and returns its
// base URL.
func startServerWith(t *testing.T, cfg celeris.Config, setup func(*celeris.Server)) string {
	t.Helper()
	began := time.Now()
	deadline := began.Add(startRetryWindow)
	for {
		base, err := tryServerWith(t, cfg, setup)
		if err == nil {
			return base
		}
		switch classifyStart(err.Error(), func() bool { return ioUringExists(t) }, time.Now().Before(deadline)) {
		case startRetry:
			time.Sleep(2 * time.Millisecond)
		case startSkip:
			t.Skipf("engine unavailable on this host: %v", err)
		default:
			t.Fatalf("server start: %v", err)
		}
	}
}

func tryServerWith(t *testing.T, cfg celeris.Config, setup func(*celeris.Server)) (string, error) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	srv := celeris.New(cfg)
	setup(srv)
	var startErr atomic.Pointer[error]
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if e := srv.StartWithListenerAndContext(ctx, ln); e != nil {
			startErr.Store(&e)
		}
	}()
	stop := func() {
		cancel()
		_ = ln.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Log("server goroutine did not exit within 5s")
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if p := startErr.Load(); p != nil {
			stop()
			return "", *p
		}
		if addr := srv.Addr(); addr != nil {
			a := addr.String()
			if c, derr := net.DialTimeout("tcp", a, 100*time.Millisecond); derr == nil {
				_ = c.Close()
				t.Cleanup(stop)
				return "http://" + a, nil
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	stop()
	return "", errors.New("server not ready within 5s")
}

// matrixClient is a client that does not follow redirects and speaks HTTP/1.1
// or, for h2, HTTP/2 with prior knowledge.
func matrixClient(t *testing.T, h2 bool) *http.Client {
	t.Helper()
	tr := &http.Transport{}
	if h2 {
		var p http.Protocols
		p.SetUnencryptedHTTP2(true)
		tr.Protocols = &p
	}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{
		Transport:     tr,
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func sessionCookieID(resp *http.Response) string {
	for _, v := range resp.Header.Values("Set-Cookie") {
		if rest, ok := strings.CutPrefix(v, "celeris_session="); ok {
			id, _, _ := strings.Cut(rest, ";")
			return id
		}
	}
	return ""
}

// TestSessionSavedBeforeResponseLeaves is the matrix: engine x protocol x
// handler (inline, Async) x response. For each, the store must hold the
// session by the time the client has the response headers, and the client's
// next request must find it.
func TestSessionSavedBeforeResponseLeaves(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "f.bin")
	if err := os.WriteFile(filePath, make([]byte, 256<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	kinds := allResponseKinds
	engines := matrixEngines()
	if testing.Short() {
		kinds = []string{respString, respStream}
		engines = engines[:1]
	}
	for _, e := range engines {
		for _, h2 := range []bool{false, true} {
			if testing.Short() && h2 {
				continue
			}
			for _, async := range []bool{false, true} {
				proto := "h1"
				if h2 {
					proto = "h2"
				}
				mode := "inline"
				if async {
					mode = "async"
				}
				t.Run(fmt.Sprintf("%s/%s/%s", engineName(e), proto, mode), func(t *testing.T) {
					runSaveMatrix(t, e, h2, async, kinds, filePath)
				})
			}
		}
	}
}

func runSaveMatrix(t *testing.T, e celeris.EngineType, h2, async bool, kinds []string, filePath string) {
	// The detachset arm (a detached goroutine that sets a value after the
	// handler has returned) exists only where the handler waits for its goroutine.
	// On HTTP/1.1 over a native engine the handler returns first, so the goroutine
	// changes the session while the middleware saves it: concurrent use of one
	// Session, which Session says needs the caller's own synchronisation. That
	// case has no defined outcome to assert (a data race under -race), so it is
	// not run there rather than run and skipped.
	if !(h2 || e == celeris.Std) {
		kinds = slices.DeleteFunc(slices.Clone(kinds), func(k string) bool { return k == respDetachSet })
	}
	st := newLeakStore(250 * time.Millisecond)
	cfg := celeris.Config{Engine: e, Workers: 2}
	if h2 {
		cfg.Protocol = celeris.H2C
	} else {
		cfg.Protocol = celeris.HTTP1
	}
	base := startServerWith(t, cfg, func(s *celeris.Server) {
		s.Use(New(Config{Store: st}))
		for _, k := range kinds {
			r := s.GET("/w/"+k, matrixHandler(k, h2 || e == celeris.Std, filePath))
			if async {
				r.Async()
			}
		}
		s.GET("/peek", func(c *celeris.Context) error {
			return c.String(200, "%s", FromContext(c).GetString("seen"))
		})
	})
	client := matrixClient(t, h2)
	for _, k := range kinds {
		t.Run(k, func(t *testing.T) {
			resp, err := client.Get(base + "/w/" + k)
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			// The headers are in. Is the session in the store?
			id := sessionCookieID(resp)
			stored := id != "" && st.has(id)
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if id == "" {
				t.Fatalf("no session cookie on the response (status %d)", resp.StatusCode)
			}
			if !stored {
				t.Errorf("the client had the response headers before the store had the session")
			}
			// The next request carries the cookie and must find the value.
			req, _ := http.NewRequest("GET", base+"/peek", nil)
			req.AddCookie(&http.Cookie{Name: "celeris_session", Value: id})
			resp2, err := client.Do(req)
			if err != nil {
				t.Fatalf("GET /peek: %v", err)
			}
			body, _ := io.ReadAll(resp2.Body)
			_ = resp2.Body.Close()
			if string(body) != "." {
				t.Errorf("the next request saw %q, want %q", body, ".")
			}
		})
	}
}
