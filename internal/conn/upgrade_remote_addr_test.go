package conn

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// peerHandler records the peer address stream 1 carries when its handler runs.
type peerHandler struct {
	mu   sync.Mutex
	peer string
	ran  bool
}

func (h *peerHandler) HandleStream(_ context.Context, s *stream.Stream) error {
	h.mu.Lock()
	h.peer, h.ran = s.RemoteAddr, true
	h.mu.Unlock()
	return nil
}

// The request of an RFC 7540 section 3.2 h2c Upgrade runs as stream 1 inside
// NewH2StateFromUpgrade, before the engine can set the address on the new
// state. Stream 1 must already hold the connection's peer address when its
// handler runs: ClientIP, RemoteAddr and everything built on them read it.
func TestUpgradeStreamOneHasThePeerAddress(t *testing.T) {
	const peer = "192.0.2.7:51234"
	req := "GET / HTTP/1.1\r\nHost: example.com\r\n" +
		"Connection: Upgrade, HTTP2-Settings\r\nUpgrade: h2c\r\nHTTP2-Settings: AAMAAABkAAQAAP__\r\n\r\n"

	state := NewH1State()
	state.EnableH2Upgrade = true
	state.RemoteAddr = peer
	err := ProcessH1(context.Background(), []byte(req), state, &peerHandler{}, func([]byte) {})
	if !errors.Is(err, ErrUpgradeH2C) || state.UpgradeInfo == nil {
		t.Fatalf("err = %v, UpgradeInfo = %v, want ErrUpgradeH2C and an UpgradeInfo", err, state.UpgradeInfo)
	}
	h := &peerHandler{}
	if _, err := NewH2StateFromUpgrade(h, H2Config{}, func([]byte) {}, nil, state.UpgradeInfo); err != nil {
		t.Fatal(err)
	}
	h.mu.Lock()
	ran, got := h.ran, h.peer
	h.mu.Unlock()
	if !ran {
		t.Fatal("the handler did not run on stream 1")
	}
	if got != peer {
		t.Fatalf("stream 1 RemoteAddr = %q when its handler ran, want %q", got, peer)
	}
}
