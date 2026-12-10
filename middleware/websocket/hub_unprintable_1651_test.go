package websocket

import (
	"strings"
	"testing"
)

// unprintable1651 is a panic value whose Error panics with the value itself:
// fmt recovers the first panic, and printing that panic value panics again,
// which fmt re-raises (celeris#1651). writeOne runs on a goroutine of its own
// and formats the recovered value; a panic out of its deferred recover would
// end the process.
type unprintable1651 struct{}

func (u *unprintable1651) Error() string { panic(u) }

// TestHubDispatchUnprintablePanicValue1651: a write and an OnSlowConn that
// panic with the value each cost only their Conn, the broadcast returns the
// panic as its error (by the value's type), and the Hub still broadcasts.
func TestHubDispatchUnprintablePanicValue1651(t *testing.T) {
	for _, where := range []string{"write", "OnSlowConn"} {
		t.Run(where, func(t *testing.T) {
			cfg := HubConfig{}
			if where == "OnSlowConn" {
				cfg.OnSlowConn = func(*Conn, error) HubPolicy { panic(&unprintable1651{}) }
			}
			h := NewHub(cfg)
			defer h.Close()
			var bad *Conn
			if where == "write" {
				bad = fakeConn(func([]byte) error { panic(&unprintable1651{}) })
			} else {
				bad = fakeConn(func([]byte) error { return errBoom })
			}
			h.Register(bad)
			h.Register(discardConn())
			h.Register(discardConn())

			delivered, err := h.Broadcast(OpBinary, []byte("x"))
			want := "panic in dispatch goroutine: panic value of type *websocket.unprintable1651"
			if err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Errorf("err = %v, want prefix %q", err, want)
			}
			if delivered != 2 {
				t.Errorf("delivered = %d, want 2", delivered)
			}
			if !bad.closed.Load() {
				t.Error("the panicking Conn was not closed")
			}
			if _, err := h.Broadcast(OpBinary, []byte("y")); err != nil {
				t.Errorf("second broadcast: %v", err)
			}
		})
	}
}
