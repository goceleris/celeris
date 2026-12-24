package celeris

import (
	"context"
	"errors"
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// celeris#1770: a successful UpgradeWebSocket changes nothing but the head a
// StreamWriter sends itself. On main and here: IsWritten stays false until Detach;
// after Detach Blob, NoContent and Respond return ErrDetached; the router's error
// answer still runs the ErrorHandler. Engine-free (public API only: it passes on
// the main tree too).
func TestUpgradeWebSocketChangesNothingElse1770(t *testing.T) {
	rec := &recordingStreamer835{}
	s := newKeptStream(rec)
	s.OnWSUpgrade = func(func([]byte)) {}
	defer s.Release()
	c := acquireContext(s)
	if !c.UpgradeWebSocket(func([]byte) {}) {
		t.Fatal("UpgradeWebSocket refused")
	}
	if c.IsWritten() {
		t.Error("IsWritten is true after UpgradeWebSocket, before Detach (main: false)")
	}
	done := c.Detach()
	if err := c.Blob(200, "text/plain", []byte("x")); !errors.Is(err, ErrDetached) {
		t.Errorf("Blob after upgrade and Detach: %v, want ErrDetached", err)
	}
	if err := c.NoContent(204); !errors.Is(err, ErrDetached) {
		t.Errorf("NoContent after upgrade and Detach: %v, want ErrDetached", err)
	}
	if err := c.Respond(200, "x"); !errors.Is(err, ErrDetached) {
		t.Errorf("Respond after upgrade and Detach: %v, want ErrDetached", err)
	}
	done()
	releaseContext(c)
}

func TestUpgradeThenErrorCallsErrorHandler1770(t *testing.T) {
	var called, detachedAtCall bool // detachedAtCall: c.detached when the ErrorHandler ran
	srv := New(Config{})
	srv.GET("/x", func(c *Context) error {
		if !c.UpgradeWebSocket(func([]byte) {}) {
			return errors.New("refused")
		}
		done := c.Detach()
		defer done()
		return errors.New("error after upgrade")
	})
	adapter := &routerAdapter{server: srv, errorHandler: func(c *Context, err error) {
		called, detachedAtCall = true, c.detached
	}}
	st := stream.NewStream(1)
	defer st.Release()
	st.Headers = [][2]string{{":method", "GET"}, {":path", "/x"}, {":scheme", "http"}, {":authority", "localhost"}}
	st.ResponseWriter = &recordingStreamer835{}
	st.OnWSUpgrade = func(func([]byte)) {}
	if err := adapter.HandleStream(context.Background(), st); err != nil {
		t.Fatalf("HandleStream: %v", err)
	}
	if !called {
		t.Error("the ErrorHandler was not called for an error returned after a successful upgrade (main: called)")
	}
	if !detachedAtCall {
		t.Error("the ErrorHandler ran on a Context that is not detached (the handler detached before it returned the error)")
	}
}
