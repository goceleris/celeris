package celeris_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// The std engine gives a connection's slot of Config.MaxConns back through
// net/http's ConnState hook (StateClosed), and a hijacked connection's through
// its wrapper. These tests check that no way a connection can end, on a TLS
// listener or in cleartext, leaves a slot held: after the run, exactly the
// limit's worth of connections are served and the next waits.

type mcStd struct {
	addr   string
	tlsCfg *tls.Config
}

func mcStartStd(t *testing.T, limit int, withTLS bool) *mcStd {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var serveLn net.Listener
	var cfg *tls.Config
	if !withTLS {
		serveLn = ln
	} else {
		cfg = &tls.Config{Certificates: []tls.Certificate{mcTLSCert(t)}, NextProtos: []string{"h2", "http/1.1"}}
		serveLn = tls.NewListener(ln, cfg)
	}
	on := true
	s := celeris.New(celeris.Config{Engine: celeris.Std, MaxConns: limit, EnableH2Upgrade: &on})
	s.GET("/ping", func(c *celeris.Context) error { return c.String(200, "ok") })
	s.GET("/drop", func(c *celeris.Context) error {
		conn, err := c.Hijack()
		if err != nil {
			return err
		}
		_, _ = io.WriteString(conn, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
		return nil // dropped, not closed
	})
	s.GET("/panic", func(c *celeris.Context) error { panic("boom") })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(ctx, serveLn) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("Start did not return")
		}
	})
	for dl := time.Now().Add(10 * time.Second); s.Addr() == nil && time.Now().Before(dl); {
		time.Sleep(10 * time.Millisecond)
	}
	return &mcStd{addr: ln.Addr().String(), tlsCfg: cfg}
}

func (s *mcStd) dial(t testing.TB) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", s.addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if s.tlsCfg != nil {
		return tls.Client(c, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"http/1.1"}})
	}
	return c
}

// mcAnsweredOn sends GET /ping on c and waits d for the answer.
func mcAnsweredOn(c net.Conn, br *bufio.Reader, d time.Duration) (bool, error) {
	_ = c.SetDeadline(time.Now().Add(d))
	if _, err := io.WriteString(c, "GET /ping HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return false, nil
		}
		return false, err
	}
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return false, nil
		}
		return false, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode == 200, nil
}

// edges: n connections are served, the (n+1)th waits, and is served once one
// of the n closes.
func (s *mcStd) edges(t *testing.T, n int) {
	t.Helper()
	var cs []net.Conn
	defer func() {
		for _, c := range cs {
			_ = c.Close()
		}
	}()
	for i := range n {
		c := s.dial(t)
		cs = append(cs, c)
		if ok, err := mcAnsweredOn(c, bufio.NewReader(c), 10*time.Second); !ok {
			t.Fatalf("only %d of %d served (err %v): a slot leaked", i, n, err)
		}
	}
	x := s.dial(t)
	defer func() { _ = x.Close() }()
	xbr := bufio.NewReader(x)
	got := make(chan bool, 1)
	go func() { ok, _ := mcAnsweredOn(x, xbr, 10*time.Second); got <- ok }()
	select {
	case ok := <-got:
		t.Fatalf("connection %d answered (ok=%v) at a limit of %d: a slot was released twice", n+1, ok, n)
	case <-time.After(400 * time.Millisecond):
	}
	_ = cs[0].Close()
	if !<-got {
		t.Fatalf("connection %d not served after a close", n+1)
	}
}

// A cleartext client sends the h2c prior-knowledge request line, a short rest of
// the preface and closes: the engine closes the connection it hijacked, so the
// slot is back at once, not at the next garbage collection.
func TestMaxConnsStdH2CPrefaceEOFReleasesTheSlot(t *testing.T) {
	s := mcStartStd(t, 1, false)
	c, err := net.Dial("tcp", s.addr)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(c, "PRI * HTTP/2.0\r\n\r\nXX")
	time.Sleep(50 * time.Millisecond)
	_ = c.Close()
	time.Sleep(200 * time.Millisecond)
	x := s.dial(t)
	defer func() { _ = x.Close() }()
	if ok, err := mcAnsweredOn(x, bufio.NewReader(x), 3*time.Second); !ok {
		t.Fatalf("after a truncated h2c preface and a client close the slot stays held (err %v)", err)
	}
}

// The same with no garbage collection to rescue it: many such clients, more
// than the limit, one after the other.
func TestMaxConnsStdH2CPrefaceEOFRepeated(t *testing.T) {
	s := mcStartStd(t, 2, false)
	for range 20 {
		c, err := net.Dial("tcp", s.addr)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(c, "PRI * HTTP/2.0\r\n\r\nXX")
		_ = c.Close()
	}
	time.Sleep(300 * time.Millisecond)
	s.edges(t, 2)
}

// A hijacked connection that the handler drops: the wrapper's cleanup gives the
// slot back when it is collected (TLS listener and cleartext).
func TestMaxConnsStdDroppedHijack(t *testing.T) {
	for _, withTLS := range []bool{false, true} {
		t.Run(fmt.Sprint("tls=", withTLS), func(t *testing.T) {
			s := mcStartStd(t, 1, withTLS)
			c := s.dial(t)
			_, _ = io.WriteString(c, "GET /drop HTTP/1.1\r\nHost: x\r\n\r\n")
			_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
			_, _ = io.Copy(io.Discard, c)
			_ = c.Close()
			var ok bool
			for dl := time.Now().Add(15 * time.Second); !ok && time.Now().Before(dl); {
				runtime.GC()
				x := s.dial(t)
				ok, _ = mcAnsweredOn(x, bufio.NewReader(x), 300*time.Millisecond)
				_ = x.Close()
			}
			if !ok {
				t.Fatal("a dropped hijacked connection did not give its slot back")
			}
		})
	}
}

// Every way a std connection can end, mixed, on a TLS listener and in cleartext:
// HTTP/1.1 and HTTP/2 requests, a connect and close, bytes no protocol matches,
// a panicking handler, a TLS handshake then close or an h2c upgrade, and a
// truncated h2c preface. Then the edges: the limit's worth served, the next one
// waits.
func TestMaxConnsStdConnStateAccounting(t *testing.T) {
	for _, withTLS := range []bool{true, false} {
		t.Run(fmt.Sprintf("tls=%v", withTLS), func(t *testing.T) {
			const limit = 3
			s := mcStartStd(t, limit, withTLS)
			scheme := "http"
			if withTLS {
				scheme = "https"
			}
			h1 := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}}
			newH2 := func() *http.Transport {
				var p http.Protocols
				if withTLS {
					p.SetHTTP2(true)
					return &http.Transport{Protocols: &p, TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}
				}
				p.SetUnencryptedHTTP2(true)
				return &http.Transport{Protocols: &p}
			}
			var failed atomic.Int64
			var wg sync.WaitGroup
			for g := range 16 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for i := range 15 {
						switch (g + i) % 7 {
						case 0: // HTTP/1.1, one request, connection closed
							resp, err := h1.Get(scheme + "://" + s.addr + "/ping")
							if err != nil {
								failed.Add(1)
								continue
							}
							_, _ = io.Copy(io.Discard, resp.Body)
							_ = resp.Body.Close()
						case 1: // HTTP/2
							tr := newH2()
							resp, err := (&http.Client{Timeout: 10 * time.Second, Transport: tr}).Get(scheme + "://" + s.addr + "/ping")
							if err != nil {
								failed.Add(1)
								tr.CloseIdleConnections()
								continue
							}
							_, _ = io.Copy(io.Discard, resp.Body)
							_ = resp.Body.Close()
							tr.CloseIdleConnections()
						case 2: // connect, close at once
							if c, err := net.Dial("tcp", s.addr); err == nil {
								_ = c.Close()
							}
						case 3: // bytes no protocol matches
							if c, err := net.Dial("tcp", s.addr); err == nil {
								_, _ = io.WriteString(c, "GET /ping HTTP/1.1\r\nHost: x\r\n\r\n\x16\x03\x01junk\r\n\r\n")
								_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
								_, _ = io.Copy(io.Discard, c)
								_ = c.Close()
							}
						case 4: // panicking handler
							if resp, err := h1.Get(scheme + "://" + s.addr + "/panic"); err == nil {
								_, _ = io.Copy(io.Discard, resp.Body)
								_ = resp.Body.Close()
							}
						case 5: // TLS handshake then close; h2c upgrade in cleartext
							if withTLS {
								c := s.dial(t)
								_ = c.(*tls.Conn).Handshake()
								_ = c.Close()
								continue
							}
							c, err := net.Dial("tcp", s.addr)
							if err != nil {
								continue
							}
							_, _ = io.WriteString(c, "GET /ping HTTP/1.1\r\nHost: x\r\nConnection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: AAMAAABkAARAAAAAAAIAAAAA\r\n\r\n")
							_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
							_, _ = c.Read(make([]byte, 64))
							_ = c.Close()
						case 6: // truncated h2c prior-knowledge preface (cleartext)
							c, err := net.Dial("tcp", s.addr)
							if err != nil {
								continue
							}
							if !withTLS {
								_, _ = io.WriteString(c, "PRI * HTTP/2.0\r\n\r\nXX")
								time.Sleep(5 * time.Millisecond)
							}
							_ = c.Close()
						}
					}
				}()
			}
			wg.Wait()
			if n := failed.Load(); n != 0 {
				t.Logf("%d requests failed (the run is about slots, not about them)", n)
			}
			time.Sleep(300 * time.Millisecond)
			s.edges(t, limit)
		})
	}
}
