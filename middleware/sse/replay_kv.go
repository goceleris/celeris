package sse

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/goceleris/celeris/middleware/store"
)

// MaxKVReplayIndex is the default soft cap on the in-memory ID index a
// [NewKVReplayStore] retains. Once reached, the oldest 25 % of entries
// are dropped; the underlying KV blobs age out via ttl independently.
// Set [KVReplayStoreConfig.MaxIndex] to override.
const MaxKVReplayIndex = 65536

// KVReplayStoreConfig tunes [NewKVReplayStore]. The KV / Prefix / TTL
// fields are required (the constructor errors when KV is nil); the
// rest have sensible defaults.
type KVReplayStoreConfig struct {
	// KV is the backing store. Required.
	KV store.KV

	// Prefix is the namespace under which event blobs and the
	// shared counter live. Defaults to no prefix when empty.
	Prefix string

	// TTL bounds the lifetime of stored event blobs. Zero means no
	// expiry — same convention as [store.KV.Set].
	TTL time.Duration

	// MaxIndex bounds the in-memory ID index. Zero or negative ⇒
	// [MaxKVReplayIndex].
	MaxIndex int

	// CounterKey is the KV key under which the cross-instance counter
	// lives. Zero value ⇒ "<prefix>seq". Only consulted when the
	// supplied [store.KV] also implements [store.Counter]; otherwise
	// the constructor falls back to a per-process counter.
	CounterKey string
}

// NewKVReplayStore backs the replay log with a [store.KV] for durability
// across restarts and (with a shared backend) across processes. Events
// live at "<Prefix>events/<id>"; TTL bounds retention.
//
// When the supplied [store.KV] also implements [store.Counter] (e.g.
// the Redis adapter via INCR), IDs are allocated atomically against
// that backend — multiple processes sharing the KV see a single
// monotonic ID space. When the KV does not implement Counter, the
// store falls back to a per-process counter; multi-instance setups
// will see ID collisions across instances.
//
// The counter has no TTL (ids keep increasing across a quiet period longer than
// TTL); the events do. A Since that lists an event whose record has expired
// skips it and returns the rest with no error, so a replay can have a hole in
// the middle for a client that was away longer than TTL (see
// [ReplayStore.Since]); set TTL longer than the longest absence you want to
// resume.
//
// Returns an error when [KVReplayStoreConfig.KV] is nil.
func NewKVReplayStore(cfg KVReplayStoreConfig) (ReplayStore, error) {
	if cfg.KV == nil {
		return nil, errors.New("sse: NewKVReplayStore requires a non-nil KV")
	}
	maxIdx := cfg.MaxIndex
	if maxIdx <= 0 {
		maxIdx = MaxKVReplayIndex
	}
	counterKey := cfg.CounterKey
	if counterKey == "" {
		counterKey = cfg.Prefix + "seq"
	}
	s := &kvStore{
		kv:         cfg.KV,
		prefix:     cfg.Prefix,
		ttl:        cfg.TTL,
		maxIndex:   maxIdx,
		counterKey: counterKey,
	}
	if c, ok := cfg.KV.(store.Counter); ok {
		s.counter = c
	}
	return s, nil
}

type kvStore struct {
	kv         store.KV
	counter    store.Counter // nil ⇒ fall back to localSeq
	prefix     string
	counterKey string
	ttl        time.Duration
	maxIndex   int
	localSeq   atomic.Uint64

	indexMu sync.Mutex
	index   []uint64 // ordered seqs the local instance has appended
}

func (s *kvStore) eventKey(id string) string {
	return s.prefix + "events/" + id
}

func (s *kvStore) nextID(ctx context.Context) (uint64, string, error) {
	if s.counter != nil {
		// No TTL on the counter: it must outlive the events, or after a quiet
		// period longer than the TTL the ids would start again at 1 and reuse
		// (overwrite) the ids of events a client may still resume from.
		n, err := s.counter.Increment(ctx, s.counterKey, 0)
		if err != nil {
			return 0, "", fmt.Errorf("kv counter increment: %w", err)
		}
		if n <= 0 {
			return 0, "", fmt.Errorf("kv counter returned non-positive value: %d", n)
		}
		return uint64(n), strconv.FormatInt(n, 10), nil
	}
	seq := s.localSeq.Add(1)
	return seq, strconv.FormatUint(seq, 10), nil
}

func (s *kvStore) Append(ctx context.Context, e Event) (string, error) {
	seq, id, err := s.nextID(ctx)
	if err != nil {
		return "", err
	}
	e.ID = id
	blob, err := json.Marshal(e)
	if err != nil {
		return "", err
	}
	if err := s.kv.Set(ctx, s.eventKey(id), blob, s.ttl); err != nil {
		return "", err
	}
	// Index insertion preserves monotonicity even under concurrent
	// Appends. Two callers can hand off the kv.Set / async-spawn in
	// different orders relative to the seq they were assigned, so a
	// blind append would produce a non-monotonic index — Since()
	// consumers rely on monotonicity to compute the resume cursor.
	// Common case (in-order arrival): O(1) append. Out-of-order
	// (concurrent Append + scheduler skew): binary-search to the
	// correct slot and shift, O(n) worst case but bounded by maxIndex
	// and rare in practice.
	s.indexMu.Lock()
	if n := len(s.index); n == 0 || s.index[n-1] < seq {
		s.index = append(s.index, seq)
	} else {
		pos := sort.Search(n, func(i int) bool { return s.index[i] >= seq })
		s.index = append(s.index, 0)
		copy(s.index[pos+1:], s.index[pos:])
		s.index[pos] = seq
	}
	// Soft cap on the in-memory index: when full, drop the oldest 25 %.
	// The blobs themselves age out via ttl in the KV; what we shed here
	// is only the local cursor list, so a Since() against an aged-out
	// cursor returns ErrLastIDUnknown — the documented behaviour.
	if len(s.index) > s.maxIndex {
		drop := s.maxIndex / 4
		if drop < 1 {
			drop = 1
		}
		s.index = append(s.index[:0], s.index[drop:]...)
	}
	s.indexMu.Unlock()
	return id, nil
}

func (s *kvStore) Since(ctx context.Context, lastID string) ([]Event, error) {
	var lastSeq uint64
	if lastID != "" {
		n, err := strconv.ParseUint(lastID, 10, 64)
		if err != nil {
			return nil, ErrLastIDUnknown
		}
		lastSeq = n
	}

	s.indexMu.Lock()
	snap := append([]uint64(nil), s.index...)
	s.indexMu.Unlock()

	if len(snap) == 0 {
		if lastID != "" {
			return nil, ErrLastIDUnknown
		}
		return nil, nil
	}

	// Cursor older than oldest known seq — gap in the local instance's
	// retention. Multi-instance setups should treat this as "fresh
	// start"; the middleware does so via ErrLastIDUnknown.
	if lastID != "" && lastSeq+1 < snap[0] {
		return nil, ErrLastIDUnknown
	}

	// Snapshot is monotonic by construction — Append maintains the
	// invariant via sorted insertion under indexMu. Find the first
	// seq strictly greater than lastSeq.
	startIdx := 0
	for startIdx < len(snap) && snap[startIdx] <= lastSeq {
		startIdx++
	}

	out := make([]Event, 0, len(snap)-startIdx)
	for i := startIdx; i < len(snap); i++ {
		id := strconv.FormatUint(snap[i], 10)
		blob, err := s.kv.Get(ctx, s.eventKey(id))
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue // event aged out, skip
			}
			return out, err
		}
		var e Event
		if err := json.Unmarshal(blob, &e); err != nil {
			return out, err
		}
		out = append(out, e)
	}
	return out, nil
}
