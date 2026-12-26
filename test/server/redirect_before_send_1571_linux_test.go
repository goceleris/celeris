//go:build linux

package celeris_test

// Context.Redirect where a before-send function (ctxkit.BeforeSend, as the
// session middleware registers) meets #1571's early return for a written or
// detached Context. On every engine:
//   - detached: Redirect returns ErrDetached, does not run the function, and
//     leaves no Location in the response headers or on the wire;
//   - written (a StreamWriter taken with the function still pending, or a
//     function registered after a Blob): Redirect returns ErrResponseWritten,
//     with the same three checks;
//   - live, a refusing function: its error, no Location left behind, and the
//     answer that replaces it carries none;
//   - live, an accepting function: it sees no Location yet, and the client gets
//     302 with Location.
// Without #1571's early return (main's Redirect before the merge), the detached
// and written cases set Location; without the written and detached part of the
// before-send block's own check, they run the function.

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"context"

	"os"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/ctxkit"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/probe"
)

// rdSkipUnlessIOUring is the root package's wdSkipUnlessIOUring for this
// external test package: the same probe, the same skip message (which the
// base-tier allow-list matches), and a failure instead of a skip under
// CELERIS_REQUIRE_IOURING_WORKERS=1.
func rdSkipUnlessIOUring(t *testing.T) {
	t.Helper()
	p := probe.Probe()
	usable := func() bool { return p.IOUringTier >= celerisengine.High && p.ProvidedBuffers }
	if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
		for dl := time.Now().Add(10 * time.Second); !usable() && time.Now().Before(dl); p = probe.Probe() {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if !usable() {
		if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
			t.Fatalf("io_uring tier=%v kernel=%s: no usable io_uring -- CELERIS_REQUIRE_IOURING_WORKERS=1 forbids skipping", p.IOUringTier, p.KernelVersion)
		}
		t.Skipf("io_uring tier=%v kernel=%s: no usable io_uring (provided buffers %t)", p.IOUringTier, p.KernelVersion, p.ProvidedBuffers)
	}
}

type rdEng struct {
	name  string
	eng   celeris.EngineType
	proto celeris.Protocol
	h2c   bool
	std   bool
}

var rdEngines = []rdEng{
	{"std/h1", celeris.Std, celeris.HTTP1, false, true},
	{"std/h2c", celeris.Std, celeris.H2C, true, true},
	{"epoll/h1", celeris.Epoll, celeris.HTTP1, false, false},
	{"h1/io_uring", celeris.IOUring, celeris.HTTP1, false, false},
	{"adaptive/h1", celeris.Adaptive, celeris.HTTP1, false, false},
	{"epoll/h2c", celeris.Epoll, celeris.H2C, true, false},
	{"h2c/io_uring", celeris.IOUring, celeris.H2C, true, false},
}

var errRDRefuse = errors.New("test: the before-send function refuses")

// rdProbe is a before-send hook that counts its calls and records whether a
// Location header was already in the response headers when it ran.
type rdProbe struct {
	calls     atomic.Int32
	locAtCall atomic.Bool
	refuseN   int32 // refuse the first refuseN calls
	f         func() error
}

func rdHasLocation(c *celeris.Context) bool {
	for _, h := range c.ResponseHeaders() {
		if strings.EqualFold(h[0], "location") {
			return true
		}
	}
	return false
}

func rdRegister(c *celeris.Context) *rdProbe {
	p := &rdProbe{}
	p.f = func() error {
		n := p.calls.Add(1)
		if rdHasLocation(c) {
			p.locAtCall.Store(true)
		}
		if n <= p.refuseN {
			return errRDRefuse
		}
		return nil
	}
	ctxkit.BeforeSend(c, &p.f)
	return p
}

// rdObs is what a handler saw at the Redirect call.
type rdObs struct {
	err        error
	callsAfter int32 // hook calls right after Redirect returned
	locHeader  bool  // Location in ResponseHeaders right after Redirect
	locAtCall  bool  // the hook saw a Location when it ran
	panicked   any
	note       string
}

func rdStart(t *testing.T, e rdEng, register func(s *celeris.Server)) (string, func()) {
	t.Helper()
	if e.eng == celeris.IOUring {
		// The root package's probe: it skips with "io_uring tier=... no usable
		// io_uring" below the high tier (the base-tier job's allow-list pattern
		// names these arms) and fails instead under CELERIS_REQUIRE_IOURING_WORKERS=1.
		rdSkipUnlessIOUring(t)
	}
	cfg := celeris.Config{Engine: e.eng, Protocol: e.proto, Addr: "127.0.0.1:0", ShutdownTimeout: 3 * time.Second}
	if !e.std {
		// Workers is left unset: the engine's own count, which on io_uring is
		// capped to what RLIMIT_MEMLOCK funds (the runner's 8 MiB funds one).
		cfg.AsyncHandlers = true
	}
	s := celeris.New(cfg)
	register(s)
	ctx, cancel := context.WithCancel(context.Background())
	sdone := make(chan error, 1)
	go func() { sdone <- s.StartWithContext(ctx) }()
	for range 600 {
		select {
		case err := <-sdone:
			cancel()
			t.Fatalf("engine %v did not start: %v", e.eng, err)
		default:
		}
		if a := s.Addr(); a != nil {
			return a.String(), func() {
				cancel()
				select {
				case <-sdone:
				case <-time.After(10 * time.Second):
				}
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	t.Fatal("no listener")
	return "", nil
}

func rdGet(t *testing.T, e rdEng, url string) (int, string, string, error) {
	t.Helper()
	tr := &http.Transport{DisableKeepAlives: true}
	if e.h2c {
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetUnencryptedHTTP2(true)
	}
	defer tr.CloseIdleConnections()
	cl := &http.Client{Transport: tr, Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := cl.Get(url)
	if err != nil {
		return 0, "", "", err
	}
	b, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, resp.Header.Get("Location"), string(b), err
}

func TestRedirectBeforeSendOnDetachedWrittenAndLive1571(t *testing.T) {
	modes := []string{"detached/goroutine", "detached/handler", "written/taken", "written/blob-then-hook", "live/refuse", "live/accept"}
	for _, e := range rdEngines {
		t.Run(e.name, func(t *testing.T) {
			obsCh := make(chan rdObs, 1)
			addr, stop := rdStart(t, e, func(s *celeris.Server) {
				for _, m := range modes {
					s.GET("/"+m, func(c *celeris.Context) error { return rdHandle(c, m, obsCh) })
				}
			})
			defer stop()
			for _, m := range modes {
				t.Run(m, func(t *testing.T) {
					st, loc, body, cerr := rdGet(t, e, "http://"+addr+"/"+m)
					var o rdObs
					select {
					case o = <-obsCh:
					case <-time.After(15 * time.Second):
						t.Fatal("handler did not report")
					}
					t.Logf("%s %s: Redirect err=%v hookCallsAfter=%d locHeaderAfter=%v hookSawLoc=%v panic=%v %s | client status=%d Location=%q body=%q err=%v",
						e.name, m, o.err, o.callsAfter, o.locHeader, o.locAtCall, o.panicked, o.note, st, loc, body, cerr)
					if o.panicked != nil {
						t.Fatalf("panic: %v", o.panicked)
					}
					if cerr != nil {
						t.Errorf("client: %v", cerr)
					}
					switch m {
					case "detached/goroutine", "detached/handler":
						if !errors.Is(o.err, celeris.ErrDetached) {
							t.Errorf("Redirect on a detached Context: err=%v, want ErrDetached", o.err)
						}
						if o.callsAfter != 0 {
							t.Errorf("Redirect on a detached Context ran the before-send hook (%d calls)", o.callsAfter)
						}
						if o.locHeader {
							t.Errorf("Redirect on a detached Context set Location in respHeaders")
						}
						if o.locAtCall {
							t.Errorf("the hook (run later by the StreamWriter) saw a Location header")
						}
						if st != 200 || loc != "" || body != "ok" {
							t.Errorf("client got status=%d Location=%q body=%q, want 200, none, ok", st, loc, body)
						}
					case "written/taken", "written/blob-then-hook":
						if !errors.Is(o.err, celeris.ErrResponseWritten) {
							t.Errorf("Redirect on a written Context: err=%v, want ErrResponseWritten", o.err)
						}
						if o.callsAfter != 0 {
							t.Errorf("Redirect on a written Context ran the before-send hook (%d calls)", o.callsAfter)
						}
						if o.locHeader {
							t.Errorf("Redirect on a written Context set Location in respHeaders")
						}
						if st != 200 || loc != "" || body != "ok" {
							t.Errorf("client got status=%d Location=%q body=%q, want 200, none, ok", st, loc, body)
						}
					case "live/refuse":
						if !errors.Is(o.err, errRDRefuse) {
							t.Errorf("refused Redirect: err=%v, want the hook's error", o.err)
						}
						if o.callsAfter != 1 || o.locHeader || o.locAtCall {
							t.Errorf("refused Redirect: calls=%d locHeader=%v hookSawLoc=%v, want 1, false, false", o.callsAfter, o.locHeader, o.locAtCall)
						}
						if st != 503 || loc != "" {
							t.Errorf("client got status=%d Location=%q, want 503 and no Location", st, loc)
						}
					case "live/accept":
						if o.err != nil || o.callsAfter != 1 || o.locAtCall || !o.locHeader {
							t.Errorf("accepted Redirect: err=%v calls=%d hookSawLoc=%v locHeader=%v, want nil, 1, false, true", o.err, o.callsAfter, o.locAtCall, o.locHeader)
						}
						if st != 302 || loc != "/x" {
							t.Errorf("client got status=%d Location=%q, want 302 /x", st, loc)
						}
					}
				})
			}
		})
	}
}

func rdHandle(c *celeris.Context, mode string, obsCh chan<- rdObs) (rerr error) {
	var o rdObs
	defer func() {
		if p := recover(); p != nil {
			o.panicked = p
		}
		obsCh <- o
	}()
	observe := func(p *rdProbe) {
		o.err = c.Redirect(302, "/x")
		o.callsAfter = p.calls.Load()
		o.locHeader = rdHasLocation(c)
	}
	answer := func(sw *celeris.StreamWriter) {
		if sw == nil {
			o.note += " [nil StreamWriter]"
			return
		}
		if err := sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}}); err != nil {
			o.note += fmt.Sprintf(" [WriteHeader: %v]", err)
		}
		if _, err := sw.Write([]byte("ok")); err != nil {
			o.note += fmt.Sprintf(" [Write: %v]", err)
		}
		if err := sw.Close(); err != nil {
			o.note += fmt.Sprintf(" [Close: %v]", err)
		}
	}
	switch mode {
	case "detached/goroutine":
		p := rdRegister(c)
		done := c.Detach()
		fin := make(chan struct{})
		go func() {
			defer close(fin)
			defer func() {
				if r := recover(); r != nil {
					o.panicked = r
				}
			}()
			observe(p)
			answer(c.StreamWriter())
			o.locAtCall = p.locAtCall.Load()
			done()
		}()
		<-fin // std and HTTP/2: the response ends with the handler
	case "detached/handler":
		p := rdRegister(c)
		done := c.Detach()
		observe(p)
		answer(c.StreamWriter())
		o.locAtCall = p.locAtCall.Load()
		done()
	case "written/taken":
		p := rdRegister(c)
		sw := c.StreamWriter() // written, hook still pending
		observe(p)
		answer(sw)
		o.locAtCall = p.locAtCall.Load()
	case "written/blob-then-hook":
		if err := c.String(200, "ok"); err != nil {
			o.note += fmt.Sprintf(" [String: %v]", err)
		}
		p := rdRegister(c) // a hook pending on a written Context
		observe(p)
		o.locAtCall = p.locAtCall.Load()
	case "live/refuse":
		p := rdRegister(c)
		p.refuseN = 1
		observe(p)
		o.locAtCall = p.locAtCall.Load()
		if err := c.String(503, "refused"); err != nil {
			o.note += fmt.Sprintf(" [String 503: %v]", err)
		}
	case "live/accept":
		p := rdRegister(c)
		observe(p)
		o.locAtCall = p.locAtCall.Load()
	}
	return nil
}
