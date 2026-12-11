//go:build linux

package celeris_test

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// celeris#1682: the epoll, io_uring and adaptive engines take only the address
// of a listener handed to StartWithListener and bind sockets of their own, so
// a TLS listener was served without TLS. They now refuse, before they start,
// any listener that is not a *net.TCPListener. The refusal comes before an
// engine exists, so these tests need no io_uring ring.

// wrappedListener adds nothing to the listener inside it, and is refused all
// the same: the engines cannot know that.
type wrappedListener struct{ net.Listener }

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
					for _, want := range []string{"the " + e.String() + " engine", "listener of type " + l.typ, "celeris.Std"} {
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
