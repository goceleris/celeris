package sse

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/internal/testhooks"
)

// TestStartHoldMemoryBound1595: what a Client holds before its stream has
// started is bounded by what it really costs, not by the bytes it will send
// (celeris#1595). A Client is filled with small writes of each kind to three
// quarters of a lowered limit, and the heap it then holds (after a GC) is at
// most holdFactor times what the hold counts, which is at most the limit. Before
// the hold kept its bytes in one buffer, an empty comment held 22 times its
// count, a small prepared event 10 times and a small blocking Send 12 times.
func TestStartHoldMemoryBound1595(t *testing.T) {
	const limit = 2 << 20
	// holdFactor is the stated bound: the hold's buffers grow by doubling, so
	// the memory is at most about twice the count; the rest is the allocator's
	// rounding.
	const holdFactor = 2.5
	SetHoldLimit(t, limit)
	pe := NewPreparedEvent(Event{Data: "x"})
	for _, tc := range []struct {
		name  string
		store bool
		write func(c *Client) error
	}{
		{"SendComment-empty", false, func(c *Client) error { return c.SendComment("") }},
		{"WritePreparedEvent-small", false, func(c *Client) error { return c.WritePreparedEvent(pe) }},
		{"Send-blocking-small", false, func(c *Client) error { return c.Send(Event{Data: "x"}) }},
		{"Send-blocking-small-store", true, func(c *Client) error { return c.Send(Event{Data: "x"}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// The heap is the whole process's: a goroutine another test left
			// behind can allocate during a reading. So the measurement is made
			// three times, each on a fresh Client after a collection, and the
			// smallest factor is judged: a flake needs three noisy readings.
			best := -1.0
			var bestWrites, bestCounted int
			var bestGrown int64
			for attempt := 0; attempt < 3; attempt++ {
				c := acquireClient(ctx, nil, cancel, "")
				if tc.store {
					c.replayStore = NewRingBuffer(16)
				}
				runtime.GC()
				var before, after runtime.MemStats
				runtime.ReadMemStats(&before)
				writes, counted := 0, 0
				for counted < limit*3/4 {
					if err := tc.write(c); err != nil {
						t.Fatalf("write %d before the limit: %v", writes+1, err)
					}
					writes++
					_, counted = HeldWrites(c)
				}
				runtime.GC()
				runtime.ReadMemStats(&after)
				grown := int64(after.HeapAlloc) - int64(before.HeapAlloc)
				factor := float64(grown) / float64(counted)
				runtime.KeepAlive(c)
				if best < 0 || factor < best {
					best, bestWrites, bestCounted, bestGrown = factor, writes, counted, grown
				}
			}
			t.Logf("%s: %d writes, %d bytes counted, heap %d (%.2fx, the smallest of three)", tc.name, bestWrites, bestCounted, bestGrown, best)
			if best > holdFactor {
				t.Errorf("%s: the hold takes %.1fx the %d bytes it counts (heap %d), want at most %.1fx", tc.name, best, bestCounted, bestGrown, holdFactor)
			}
		})
	}
}

// failingSinceStore is a ReplayStore whose Since fails (the store cannot say
// what a client missed); Append records what it is given.
type failingSinceStore struct {
	mu       sync.Mutex
	appended []string
}

func (s *failingSinceStore) Append(_ context.Context, e Event) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.appended = append(s.appended, e.Data)
	return "n" + e.Data, nil
}

func (s *failingSinceStore) Since(context.Context, string) ([]Event, error) {
	return nil, errors.New("store down")
}

// TestStartFailedReplayWritesNothing1595: when the ReplayStore cannot say what
// the client missed (Since fails), the stream ends after the headers and the
// retry line with nothing else written. A Send held from OnConnect is appended
// to the store, not written: an event written then would carry an ID past the
// range the client missed, and its reconnect would skip that range for good.
// Before the fix the held Send was written with a new ID.
func TestStartFailedReplayWritesNothing1595(t *testing.T) {
	store := &failingSinceStore{}
	ctx, _ := celeristest.NewContextT(t, "GET", "/events", celeristest.WithHeader("last-event-id", "7"))
	ss := &seqStreamer{}
	testhooks.Stream(ctx).ResponseWriter = ss
	h := New(Config{
		HeartbeatInterval: -1,
		RetryInterval:     1000,
		ReplayStore:       store,
		OnConnect: func(_ *celeris.Context, c *Client) error {
			if err := c.Send(Event{Data: "held"}); err != nil {
				t.Errorf("Send from OnConnect: %v, want nil (held)", err)
			}
			_ = c.SendComment("held comment")
			return nil
		},
		Handler: func(*Client) { t.Error("Handler ran after the replay failed") },
	})
	if err := h(ctx); err != nil {
		t.Fatalf("GET: %v", err)
	}
	got := ss.calls()
	if want := "header|retry: 1000|close"; got != want {
		t.Errorf("calls %q, want %q (nothing after the retry line)", got, want)
	}
	if strings.Contains(got, "id: ") || strings.Contains(got, "held") {
		t.Errorf("a held write reached the client after a failed replay: %q", got)
	}
	store.mu.Lock()
	defer store.mu.Unlock()
	if len(store.appended) != 1 || store.appended[0] != "held" {
		t.Errorf("store got %q, want the held Send appended once, for the reconnect", store.appended)
	}
}
