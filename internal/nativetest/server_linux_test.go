//go:build linux

package nativetest_test

import (
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// TestStartRetriesAPortTakenInTheGap: on the epoll engine a foreign listener
// takes the port in the gap of StartWithListener; the start is refused with
// ErrAddrInUse, the helper logs it and starts a new server on a fresh port,
// and the address it hands over is answered by the test's own server, not by
// the foreign listener.
//
// The first attempt's Start closes the listener itself, lets the foreign
// listener bind the port and only then hands the closed listener over: the
// engine reads its address and finds the port taken, as it does when the port
// is lost between its own close and its loops' bind, which once happened in CI
// (celeris#1653). A wrapper whose Close takes the port cannot be used: the
// native engines accept only a *net.TCPListener (celeris#1682).
func TestStartRetriesAPortTakenInTheGap(t *testing.T) {
	var first net.Listener
	taken := make(chan net.Listener, 1)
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
				if attempts == 1 {
					first = ln
				}
				return ln, err
			},
			Start: func(s *celeris.Server, ln net.Listener) error {
				if ln == first {
					addr := ln.Addr().String()
					_ = ln.Close()
					other, err := net.Listen("tcp", addr)
					if err != nil {
						return fmt.Errorf("harness: the foreign listener could not bind %s: %v", addr, err)
					}
					taken <- other
				}
				return s.StartWithListener(ln)
			},
		})
		select {
		case foreign = <-taken:
		default:
			tb.Fatal("harness: no foreign listener took the first port")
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
