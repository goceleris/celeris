package celeris

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/nativetest"
)

// TestStartWithListener_DefaultEngine is celeris#614 at the documented entry
// point: Server.StartWithListener on the DEFAULT engine, which on Linux is
// adaptive. Every adaptive cell of the nightly died here — the adaptive
// engine ignored the supplied listener, invented its own port, and the
// sub-engine constructor rejected the mismatch ("ambiguous configuration:
// Addr=... but Listener is bound to ..."), so the server never started.
//
// The config is built exactly the way the validation reference apps build it:
// Addr carries the "<host>:0" from -bind and the caller binds that itself
// before handing celeris the listener.
func TestStartWithListener_DefaultEngine(t *testing.T) {
	// nativetest binds 127.0.0.1:0, hands the listener over with
	// StartWithListenerAndContext, fails at once on a Start error, and
	// returns once the server reports its own address, which it checks is on
	// the listener's port: it must be serving on the listener's OWN address,
	// not one it picked. A /ping on the listener's address is not that
	// proof: the adaptive engine closes the listener and rebinds the port,
	// and another server can take it in between and answer (celeris#1653);
	// the helper then starts again on a fresh port.
	r := nativetest.StartContext(t, func() *Server {
		s := New(Config{Addr: "127.0.0.1:0", Workers: 2}) // no Engine: the default is adaptive on Linux
		s.GET("/ping", func(c *Context) error { return c.String(http.StatusOK, "ok") })
		return s
	})
	s := r.Server
	// One request, no retry: 60 s covers a connect the kernel completes only
	// after resending a SYN that a full conntrack table on a busy runner
	// dropped (1+2+4+8+16 s); the readiness wait it replaces retried instead.
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Get("http://" + r.Addr + "/ping")
	if err != nil {
		t.Fatalf("GET /ping on %s: %v", r.Addr, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("GET /ping = %d %q, want 200 \"ok\"", resp.StatusCode, body)
	}

	if info := s.EngineInfo(); info == nil || info.Type != Adaptive {
		t.Fatalf("engine = %v, want adaptive (the Linux default)", info)
	}

	r.Cancel()
	sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer scancel()
	_ = s.Shutdown(sctx)
	select {
	case <-r.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("StartWithListenerAndContext did not return after shutdown")
	}
}
