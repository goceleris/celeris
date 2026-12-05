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
// TTL); the events do, and with a TTL of 0 (the default) they do not expire at
// all: the index lists the last MaxIndex events (65,536 by default), and when it
// drops the oldest quarter the store deletes their records (in the background,
// one Delete per event recorded), so the KV holds about MaxIndex records of this
// store, not every event ever recorded. A Since that lists an event whose record
// has expired or been deleted by that eviction skips it and returns the rest with
// no error, so a replay can have a hole in the middle for a client that was away
// longer than TTL or that fell out of the index while it was being read (see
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

	evictMu    sync.Mutex
	evictQueue []uint64 // seqs dropped from the index, whose records are to be deleted
	evicting   bool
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
	// Soft cap on the in-memory index: when full, drop the oldest 25 %. A Since
	// against an aged-out cursor returns ErrLastIDUnknown. The records of the
	// events dropped are deleted from the KV (evict), or a KV without a TTL
	// would keep every event ever recorded.
	var dropped []uint64
	if len(s.index) > s.maxIndex {
		drop := s.maxIndex / 4
		if drop < 1 {
			drop = 1
		}
		dropped = append(dropped, s.index[:drop]...)
		s.index = append(s.index[:0], s.index[drop:]...)
	}
	s.indexMu.Unlock()
	if len(dropped) > 0 {
		s.evict(dropped)
	}
	return id, nil
}

// evict deletes the records of events the index no longer lists. It is off the
// publish path: one goroutine at a time takes what has been queued and deletes it
// record by record (one Delete per event recorded, in steady state, so on a
// networked KV one more round trip per event, in the background); the Delete
// errors are ignored, since a record that stays is no worse than before. A
// reader that took an id from the index before it was dropped and then reads a
// deleted record skips it, as for a record that expired.
func (s *kvStore) evict(seqs []uint64) {
	s.evictMu.Lock()
	s.evictQueue = append(s.evictQueue, seqs...)
	if s.evicting {
		s.evictMu.Unlock()
		return
	}
	s.evicting = true
	s.evictMu.Unlock()
	go func() {
		for {
			s.evictMu.Lock()
			batch := s.evictQueue
			s.evictQueue = nil
			if len(batch) == 0 {
				s.evicting = false
				s.evictMu.Unlock()
				return
			}
			s.evictMu.Unlock()
			for _, seq := range batch {
				_ = s.kv.Delete(context.Background(), s.eventKey(strconv.FormatUint(seq, 10)))
			}
		}
	}()
}

func (s *kvStore) Since(ctx context.Context, lastID string) ([]Event, error) {
	pg, err := s.sinceLimit(ctx, lastID, 0)
	return pg.events, err
}

// sinceLimit is Since with at most limit entries of the index (limit <= 0: all
// of them), for the Broker's catch-up (see ringStore.sinceLimit). It copies only
// the part of the index it reads, and reads that many records. last is the id of
// the last index entry it read, also when that record was gone, so that the
// catch-up can go on from it.
func (s *kvStore) sinceLimit(ctx context.Context, lastID string, limit int) (replayPage, error) {
	var lastSeq uint64
	if lastID != "" {
		n, err := strconv.ParseUint(lastID, 10, 64)
		if err != nil {
			return replayPage{}, ErrLastIDUnknown
		}
		lastSeq = n
	}

	s.indexMu.Lock()
	if len(s.index) == 0 {
		s.indexMu.Unlock()
		if lastID != "" {
			return replayPage{}, ErrLastIDUnknown
		}
		return replayPage{}, nil
	}
	// Cursor older than oldest known seq: a gap in the local instance's
	// retention. The Broker treats this as a fresh start (ErrLastIDUnknown).
	if lastID != "" && lastSeq+1 < s.index[0] {
		s.indexMu.Unlock()
		return replayPage{}, ErrLastIDUnknown
	}
	// The index is sorted: find the first seq strictly greater than lastSeq.
	startIdx := sort.Search(len(s.index), func(i int) bool { return s.index[i] > lastSeq })
	end := len(s.index)
	more := false
	if limit > 0 && end-startIdx > limit {
		end, more = startIdx+limit, true
	}
	snap := append([]uint64(nil), s.index[startIdx:end]...)
	s.indexMu.Unlock()
	if len(snap) == 0 {
		return replayPage{}, nil
	}

	pg := replayPage{events: make([]Event, 0, len(snap)), last: strconv.FormatUint(snap[len(snap)-1], 10), more: more}
	for _, seq := range snap {
		id := strconv.FormatUint(seq, 10)
		blob, err := s.kv.Get(ctx, s.eventKey(id))
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue // event aged out, skip
			}
			return pg, err
		}
		var e Event
		if err := json.Unmarshal(blob, &e); err != nil {
			return pg, err
		}
		pg.events = append(pg.events, e)
	}
	return pg, nil
}
