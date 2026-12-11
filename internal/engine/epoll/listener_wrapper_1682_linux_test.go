//go:build linux

package epoll

import (
	"context"
	"crypto/tls"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/portcheck"
)

// TestRefusesWrappedListener1682 checks that the engine stops at start when the
// listener it is given wraps what it does with a connection, instead of serving
// its address without TLS.
func TestRefusesWrappedListener1682(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	e, err := New(handedConfig1654(tls.NewListener(ln, &tls.Config{})), okHandler658{})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err = e.Listen(ctx)

	var unsupported *portcheck.UnsupportedListener
	if !errors.As(err, &unsupported) {
		t.Fatalf("Listen() = %v, want a *portcheck.UnsupportedListener", err)
	}
	if unsupported.Engine != "epoll" {
		t.Fatalf("Engine = %q, want epoll", unsupported.Engine)
	}
}
