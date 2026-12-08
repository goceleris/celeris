//go:build linux

package nativetest_test

import (
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// gapListener is the listener of the first attempt in
// TestStartRetriesAPortTakenInTheGap. Its Close closes the real listener and
// returns only after another goroutine has bound the port just freed: the
// moment, inside StartWithListener, between the engine's close of the
// listener it was given and its loops' bind, is then always lost to a foreign
// listener, as it was once in CI (celeris#1653).
type gapListener struct {
	net.Listener
	once    sync.Once
	foreign chan net.Listener
	err     error
}

func (g *gapListener) Close() error {
	err := g.Listener.Close()
	g.once.Do(func() {
		addr := g.Listener.Addr().String()
		taken := make(chan struct{})
		go func() {
			defer close(taken)
			ln, lerr := net.Listen("tcp", addr)
			if lerr != nil {
				g.err = lerr
				return
			}
			g.foreign <- ln
		}()
		<-taken
	})
	return err
}

// TestStartRetriesAPortTakenInTheGap: on the epoll engine a foreign listener
// takes the port in the gap of StartWithListener; the start is refused with
// ErrAddrInUse, the helper logs it and starts a new server on a fresh port,
// and the address it hands over is answered by the test's own server, not by
// the foreign listener.
func TestStartRetriesAPortTakenInTheGap(t *testing.T) {
	gap := &gapListener{foreign: make(chan net.Listener, 1)}
	attempts := 0
	var foreign net.Listener
	rec := run(t, func(tb testing.TB) {
		r := nativetest.StartOpts(tb, func() *celeris.Server {
			s := celeris.New(celeris.Config{Engine: celeris.Epoll, Workers: 2})
			s.GET("/who", func(c *celeris.Context) error { return c.String(200, "mine") })
			return s
		}, nativetest.Options[*celeris.Server]{
			Listen: func() (net.Listener, error) {
				attempts++
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil || attempts > 1 {
					return ln, err
				}
				gap.Listener = ln
				return gap, nil
			},
		})
		select {
		case foreign = <-gap.foreign:
		default:
			tb.Fatalf("harness: no foreign listener took the first port (%v)", gap.err)
		}
		defer func() { _ = foreign.Close() }()
		if r.Addr == foreign.Addr().String() {
			tb.Fatalf("the helper handed over the foreign listener's address %s", r.Addr)
		}
		// 60 s: more than the kernel's SYN retransmits (1+2+4+8+16 s) after
		// a SYN that a full conntrack table on a busy runner dropped.
		c, err := net.DialTimeout("tcp", r.Addr, 60*time.Second)
		if err != nil {
			tb.Fatalf("dial %s: %v", r.Addr, err)
		}
		defer func() { _ = c.Close() }()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.WriteString(c, "GET /who HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil {
			tb.Fatalf("write: %v", err)
		}
		b, _ := io.ReadAll(c)
		if !strings.HasPrefix(string(b), "HTTP/1.1 200") || !strings.HasSuffix(string(b), "mine") {
			tb.Fatalf("the server at %s answered %q; want the test's own server's 200 \"mine\"", r.Addr, b)
		}
	})
	if rec.failed {
		t.Fatalf("the helper or the check failed: %s", rec.fatal)
	}
	if attempts != 2 {
		t.Fatalf("%d listeners bound, want 2 (the taken one and a fresh one)", attempts)
	}
	got := rec.retries()
	if len(got) != 1 || !strings.Contains(got[0], "another listener holds the address") {
		t.Fatalf("retries logged: %q; want one, for the address-in-use refusal", got)
	}
}
