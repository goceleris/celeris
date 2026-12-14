//go:build linux

package celeris_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/netutil"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// celeris#1682: the epoll, io_uring and adaptive engines serve the raw TCP
// socket only. They take the address of a listener handed to StartWithListener
// and bind sockets of their own, so a TLS listener was served without TLS, and
// any other wrapper was dropped the same way. They now refuse, before they
// start, any listener that is not a *net.TCPListener. The refusal comes before
// an engine exists, so its test needs no io_uring ring.

// wrappedListener adds nothing to the listener inside it, and is refused all
// the same: the engines cannot know that.
type wrappedListener struct{ net.Listener }

// proxyProtoListener is the shape of a PROXY protocol wrapper: its Accept
// takes the header line off the connection before the server reads a byte.
type proxyProtoListener struct{ net.Listener }

func (l *proxyProtoListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	r := bufio.NewReader(c)
	if _, err := r.ReadString('\n'); err != nil {
		_ = c.Close()
		return nil, err
	}
	return &proxyProtoConn{Conn: c, r: r}, nil
}

type proxyProtoConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *proxyProtoConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// embeddedTCPListener has every method of a *net.TCPListener and is not one:
// an Accept of its own would never run.
type embeddedTCPListener struct{ *net.TCPListener }

func TestNativeEnginesRefuseAListenerTheyCannotServe(t *testing.T) {
	tcp := func(t *testing.T) net.Listener {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		return ln
	}
	listeners := []struct {
		name  string
		typ   string
		build func(t *testing.T) net.Listener
	}{
		{"tls", "*tls.listener", func(t *testing.T) net.Listener {
			return tls.NewListener(tcp(t), &tls.Config{Certificates: []tls.Certificate{mcTLSCert(t)}})
		}},
		{"netutil.LimitListener", "*netutil.limitListener", func(t *testing.T) net.Listener {
			return netutil.LimitListener(tcp(t), 8)
		}},
		{"proxy-protocol", "*celeris_test.proxyProtoListener", func(t *testing.T) net.Listener {
			return &proxyProtoListener{tcp(t)}
		}},
		{"wrapper", "celeris_test.wrappedListener", func(t *testing.T) net.Listener {
			return wrappedListener{tcp(t)}
		}},
		{"embedded", "celeris_test.embeddedTCPListener", func(t *testing.T) net.Listener {
			return embeddedTCPListener{tcp(t).(*net.TCPListener)}
		}},
		{"unix", "*net.UnixListener", func(t *testing.T) net.Listener {
			ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "s"))
			if err != nil {
				t.Fatal(err)
			}
			return ln
		}},
	}
	entries := []struct {
		name  string
		start func(s *celeris.Server, ln net.Listener) error
	}{
		{"StartWithListener", func(s *celeris.Server, ln net.Listener) error { return s.StartWithListener(ln) }},
		{"StartWithListenerAndContext", func(s *celeris.Server, ln net.Listener) error {
			return s.StartWithListenerAndContext(context.Background(), ln)
		}},
	}
	quiet := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, e := range []celeris.EngineType{celeris.Epoll, celeris.IOUring, celeris.Adaptive} {
		for _, l := range listeners {
			for _, entry := range entries {
				t.Run(e.String()+"/"+l.name+"/"+entry.name, func(t *testing.T) {
					ln := l.build(t)
					defer func() { _ = ln.Close() }()
					network, addr := ln.Addr().Network(), ln.Addr().String()
					s := celeris.New(celeris.Config{Engine: e, Workers: 2, Logger: quiet})
					done := make(chan error, 1)
					go func() { done <- entry.start(s, ln) }()
					var err error
					select {
					case err = <-done:
					case <-time.After(15 * time.Second):
						ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
						defer cancel()
						_ = s.Shutdown(ctx)
						t.Fatalf("the server started on a %s listener; want a refusal", l.typ)
					}
					if err == nil {
						t.Fatalf("returned nil on a %s listener; want a refusal", l.typ)
					}
					for _, want := range []string{
						"the " + e.String() + " engine", "listener of type " + l.typ,
						"raw TCP socket only", "celeris.Std", "terminate TLS in front of the server",
					} {
						if !strings.Contains(err.Error(), want) {
							t.Errorf("error %q does not say %q", err, want)
						}
					}
					// Nothing serves the address, and the listener handed over
					// is closed, as after any failed start (celeris#737).
					if c, derr := net.DialTimeout(network, addr, time.Second); derr == nil {
						_ = c.Close()
						t.Errorf("a dial to %s still connects after the refusal", addr)
					}
					if _, aerr := ln.Accept(); !errors.Is(aerr, net.ErrClosed) {
						t.Errorf("the listener was left open: Accept returned %v", aerr)
					}
				})
			}
		}
	}
}

// listenerFromDescriptor is a *net.TCPListener made by net.FileListener, the
// way a process gets one from a descriptor it was handed, and the only holder
// of its socket: the listener and the file it came from are closed.
func listenerFromDescriptor() (net.Listener, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer func() { _ = ln.Close() }()
	f, err := ln.(*net.TCPListener).File()
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return net.FileListener(f)
}

// A *net.TCPListener from net.FileListener passes the check and serves on
// every native engine. (A socket that another process still holds is refused
// later, by the address check of celeris#1589, which is not this one.)
func TestNativeEnginesServeATCPListenerFromADescriptor(t *testing.T) {
	engines := []celeris.EngineType{celeris.Epoll, celeris.Adaptive}
	if ok, p := keptProbeIOUring(t); ok {
		engines = append(engines, celeris.IOUring)
	} else if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
		t.Fatalf("io_uring tier=%s kernel=%s, and CELERIS_REQUIRE_IOURING_WORKERS=1 forbids dropping the io_uring arm", p.IOUringTier, p.KernelVersion)
	} else {
		t.Logf("io_uring tier=%s kernel=%s: io_uring arm not run", p.IOUringTier, p.KernelVersion)
	}
	for _, e := range engines {
		t.Run(e.String(), func(t *testing.T) {
			r := nativetest.StartOpts(t, func() *celeris.Server {
				s := celeris.New(celeris.Config{Engine: e, Workers: 2})
				s.GET("/ping", func(c *celeris.Context) error { return c.String(http.StatusOK, "pong") })
				return s
			}, nativetest.Options[*celeris.Server]{Listen: listenerFromDescriptor})
			client := &http.Client{Timeout: 60 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			resp, err := client.Get("http://" + r.Addr + "/ping")
			if err != nil {
				t.Fatalf("GET /ping: %v", err)
			}
			body, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusOK || string(body) != "pong" {
				t.Fatalf("GET /ping = %d %q, want 200 \"pong\"", resp.StatusCode, body)
			}
		})
	}
}

// The std engine serves the listener it is given, through the same call.
func TestStdServesATLSListener(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	s := celeris.New(celeris.Config{Engine: celeris.Std})
	s.GET("/ping", func(c *celeris.Context) error { return c.String(http.StatusOK, "pong") })
	tlsLn := tls.NewListener(ln, &tls.Config{Certificates: []tls.Certificate{mcTLSCert(t)}})
	done := make(chan error, 1)
	go func() { done <- s.StartWithListener(tlsLn) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = s.Shutdown(ctx)
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			t.Error("StartWithListener did not return")
		}
	})
	// The listener is bound already, so a request made before the server
	// accepts waits in its queue.
	client := &http.Client{
		Timeout:   30 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true},
	}
	resp, err := client.Get("https://" + addr + "/ping")
	if err != nil {
		t.Fatalf("HTTPS request: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "pong" || resp.TLS == nil {
		t.Fatalf("HTTPS request = %d %q, TLS %v; want 200 \"pong\" over TLS", resp.StatusCode, body, resp.TLS != nil)
	}
	plain, err := client.Get("http://" + addr + "/ping")
	if err != nil {
		t.Fatalf("plain request: %v", err)
	}
	_ = plain.Body.Close()
	if plain.StatusCode != http.StatusBadRequest {
		t.Errorf("a plain request to the TLS port got %d, want 400", plain.StatusCode)
	}
}
