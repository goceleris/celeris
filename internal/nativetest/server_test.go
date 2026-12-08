package nativetest_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// TestStartFailsAtOnceOnACelerisStartError: a real server whose Start fails
// for a reason other than the address (an engine type no factory knows) fails
// the test at once with Start's own error, with no retry.
func TestStartFailsAtOnceOnACelerisStartError(t *testing.T) {
	built := 0
	begin := time.Now()
	rec := run(t, func(tb testing.TB) {
		nativetest.Start(tb, func() *celeris.Server {
			built++
			return celeris.New(celeris.Config{Engine: celeris.EngineType(250)})
		})
		tb.Fatalf("harness: Start returned for a server that never started")
	})
	if !rec.failed || !strings.Contains(rec.fatal, "unknown engine type") {
		t.Fatalf("failed=%v with %q; want the test failed with Start's error (unknown engine type)", rec.failed, rec.fatal)
	}
	if built != 1 || len(rec.retries()) != 0 {
		t.Fatalf("%d servers built and %d retries logged; want 1 and 0", built, len(rec.retries()))
	}
	if d := time.Since(begin); d > 5*time.Second {
		t.Fatalf("the failure took %v; want it as soon as Start returned", d)
	}
}

// TestStartAddrServesOnTheEnginesOwnPort: StartAddr hands mk the port-0
// address, the server (the default engine: adaptive on Linux, std elsewhere)
// binds a port of its own with no listener handed over, and the address
// returned is that port, which the test's own route answers.
func TestStartAddrServesOnTheEnginesOwnPort(t *testing.T) {
	var got string
	r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
		got = addr
		s := celeris.New(celeris.Config{Addr: addr, Workers: 2})
		s.GET("/who", func(c *celeris.Context) error { return c.String(200, "mine") })
		return s
	}, nativetest.Options[*celeris.Server]{})
	if got != nativetest.Port0 {
		t.Fatalf("mk was given %q, want %q", got, nativetest.Port0)
	}
	_, port, err := net.SplitHostPort(r.Addr)
	if err != nil || port == "0" {
		t.Fatalf("StartAddr returned %q; want a bound port", r.Addr)
	}
	// 60 s: more than the kernel's SYN retransmits (1+2+4+8+16 s) after a
	// SYN that a full conntrack table on a busy runner dropped.
	cl := &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	resp, err := cl.Get("http://" + r.Addr + "/who")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(b) != "mine" {
		t.Fatalf("the server at %s answered %d %q; want 200 \"mine\"", r.Addr, resp.StatusCode, b)
	}
	r.Cancel()
	if err := r.Wait(); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("Start returned %v after the cancel", err)
	}
}
