package conn

import (
	"context"
	"testing"
)

// TestDeliversWSMatchesProcessH1 pins DeliversWS to the condition ProcessH1
// tests first: bytes go to the WebSocket sink only on a detached conn that has
// a delivery callback. A detached conn without one (SSE), an open conn with
// the callback installed but not yet detached (the upgrade's own request), and
// a plain conn all report false.
func TestDeliversWSMatchesProcessH1(t *testing.T) {
	st := NewH1State()
	if st.DeliversWS() {
		t.Fatal("a plain conn must not report a websocket delivery")
	}
	st.WSDataDelivery = func([]byte) {}
	if st.DeliversWS() {
		t.Fatal("a conn with the callback but not detached (the upgrade request) must not report one")
	}
	st.Detached.Store(true)
	if !st.DeliversWS() {
		t.Fatal("a detached conn with the callback must report one")
	}
	// ProcessH1 agrees: it delivers the bytes and parses nothing.
	var got []byte
	st.WSDataDelivery = func(b []byte) { got = append(got, b...) }
	if err := ProcessH1(context.Background(), []byte("frame"), st, nil, func([]byte) {}); err != nil {
		t.Fatalf("ProcessH1: %v", err)
	}
	if string(got) != "frame" {
		t.Fatalf("ProcessH1 delivered %q, want %q", got, "frame")
	}
	st.WSDataDelivery = nil
	if st.DeliversWS() {
		t.Fatal("a detached conn without the callback (SSE) must not report one")
	}
}
