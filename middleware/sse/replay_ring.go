package sse

import (
	"context"
	"strconv"
	"sync"
)

// NewRingBuffer constructs an in-memory [ReplayStore] retaining the last
// `size` appended events. Append is O(1); Since is O(retained-after-lastID).
// IDs are sequential decimal strings starting at 1, so a numerically
// larger ID is always more recent (within a single ring instance). Each
// entry holds a copy of the appended event's strings.
//
// Set it as [BrokerConfig.ReplayStore]; a ring belongs to one Broker.
//
// `size` is clamped to 1 if non-positive.
func NewRingBuffer(size int) ReplayStore {
	if size <= 0 {
		size = 1
	}
	return &ringStore{
		entries: make([]ringEntry, size),
		cap:     size,
	}
}

type ringEntry struct {
	seq   uint64
	event Event
}

type ringStore struct {
	mu      sync.Mutex
	entries []ringEntry
	head    int // index of the next slot to write
	count   int // number of valid entries (capped at cap)
	cap     int
	nextSeq uint64
}

// Append keeps a copy of e's strings: the ring holds the entry until it is
// overwritten, and the caller's strings can be another request's views
// (see [Broker.Publish]). e.ID is replaced by the ring's own ID, so it is not
// copied.
func (r *ringStore) Append(_ context.Context, e Event) (string, error) {
	e.ID = ""
	e = ownEvent(e)
	r.mu.Lock()
	r.nextSeq++
	seq := r.nextSeq
	id := strconv.FormatUint(seq, 10)
	e.ID = id
	r.entries[r.head] = ringEntry{seq: seq, event: e}
	r.head = (r.head + 1) % r.cap
	if r.count < r.cap {
		r.count++
	}
	r.mu.Unlock()
	return id, nil
}

func (r *ringStore) Since(ctx context.Context, lastID string) ([]Event, error) {
	pg, err := r.sinceLimit(ctx, lastID, 0)
	return pg.events, err
}

// sinceLimit is Since with at most limit events (limit <= 0: all of them), for
// the Broker's catch-up, which reads the store in pieces so that the memory a
// reconnecting subscriber holds does not depend on how much the store retains.
// The result allocates for what it returns, not for what the ring holds.
func (r *ringStore) sinceLimit(_ context.Context, lastID string, limit int) (replayPage, error) {
	var lastSeq uint64
	if lastID != "" {
		n, err := strconv.ParseUint(lastID, 10, 64)
		if err != nil {
			return replayPage{}, ErrLastIDUnknown
		}
		lastSeq = n
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	if r.count == 0 {
		if lastID != "" {
			return replayPage{}, ErrLastIDUnknown
		}
		return replayPage{}, nil
	}

	start := (r.head - r.count + r.cap) % r.cap
	oldestSeq := r.entries[start].seq

	// Cursor older than oldest retained entry: the caller has fallen out
	// of the retention window.
	if lastID != "" && lastSeq+1 < oldestSeq {
		return replayPage{}, ErrLastIDUnknown
	}
	// Cursor past the newest entry: an id this ring never recorded (one from
	// before a restart). An empty read would tell the Broker the client is
	// caught up, and the events recorded after it while the catch-up runs would
	// reach the client twice (see ReplayStore.Since).
	if lastID != "" && lastSeq > oldestSeq+uint64(r.count)-1 {
		return replayPage{}, ErrLastIDUnknown
	}

	// The retained entries have consecutive sequence numbers from oldestSeq.
	skip := 0
	if lastSeq >= oldestSeq {
		if lastSeq-oldestSeq+1 >= uint64(r.count) {
			return replayPage{}, nil
		}
		skip = int(lastSeq - oldestSeq + 1)
	}
	n := r.count - skip
	more := false
	if limit > 0 && n > limit {
		n, more = limit, true
	}
	out := make([]Event, 0, n)
	for i := skip; i < skip+n; i++ {
		out = append(out, r.entries[(start+i)%r.cap].event)
	}
	return replayPage{events: out, last: out[len(out)-1].ID, more: more}, nil
}
