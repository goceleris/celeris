package conn

import (
	"context"
	"testing"
	"time"
	"unsafe"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// heldPoolHandler1505 sends every stream to the h2 worker pool, and reads
// stream 1's pseudo-headers only when released.
type heldPoolHandler1505 struct {
	release chan struct{}
	got     chan [2]string
}

func (h *heldPoolHandler1505) RouteAsync(string, string) bool { return true }
func (h *heldPoolHandler1505) HasAsyncRoutes() bool           { return true }

func (h *heldPoolHandler1505) HandleStream(_ context.Context, s *stream.Stream) error {
	<-h.release
	var method, path string
	for _, kv := range s.GetHeaders() {
		switch kv[0] {
		case ":method":
			method = kv[1]
		case ":path":
			path = kv[1]
		}
	}
	h.got <- [2]string{method, path}
	return nil
}

// The method and path of an h2c upgrade request are views of the HTTP/1 read
// buffer, which the engine reads into again as soon as the connection has
// switched. A stream 1 that runs on the worker pool (celeris#1505: an sse.New
// route's) reads them after that, so it must have its own copies.
func TestUpgradeStream1OnThePoolOwnsMethodAndPath1505(t *testing.T) {
	buf := []byte("GET/events?room=7")
	info := &UpgradeInfo{
		Method:  unsafe.String(&buf[0], 3),
		URI:     unsafe.String(&buf[3], len(buf)-3),
		Headers: [][2]string{{"host", "example.com"}},
	}
	h := &heldPoolHandler1505{release: make(chan struct{}), got: make(chan [2]string, 1)}
	state, err := NewH2StateFromUpgrade(h, H2Config{}, func([]byte) {}, nil, info)
	if err != nil {
		t.Fatalf("NewH2StateFromUpgrade: %v", err)
	}
	defer CloseH2(state)

	// The next read lands in the buffer while the handler has not started.
	for i := range buf {
		buf[i] = 'Z'
	}
	close(h.release)
	select {
	case got := <-h.got:
		if got != [2]string{"GET", "/events?room=7"} {
			t.Errorf("stream 1 on the pool read method %q path %q, want GET /events?room=7", got[0], got[1])
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not finish")
	}
}
