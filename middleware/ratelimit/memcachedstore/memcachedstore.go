// Package memcachedstore provides a memcached-backed [ratelimit.Store]
// (token-bucket) built on the native celeris [driver/memcached]
// client. Drop-in rival to [middleware/ratelimit/redisstore] for
// deployments that prefer memcached.
//
// Memcached does not support server-side scripting (no Lua EVALSHA),
// so the atomic token-bucket update is implemented via a CAS loop:
// Gets retrieves state + CAS token, the client computes new state,
// then CAS writes it back. On CAS conflict (another goroutine won the
// race) we retry up to [maxCASRetries] times. In the uncontended
// common case this is a single Gets + CAS round trip.
//
// Atomicity is per-key: each key's bucket is updated atomically via
// its own CAS loop. Cross-key operations are independent.
//
// Under heavy contention on a single key the store admits at most Burst plus
// RPS times the elapsed time while the key stays cached; with a small Burst it
// can admit less, because refill that accrues while the bucket is already full
// is dropped; and an Allow call that exhausts its CAS retries is denied, not
// failed: it admits nothing, so the limit still holds, and the caller is
// answered with a 429 and a reset time one token's refill away. Such calls
// are counted in [Store.ExhaustedTotal]. The cost is that a key many callers
// race for can be throttled below its limit (the more callers, the more calls
// lose every round); for a key like that use the in-memory or the Redis store,
// which have no CAS loop. A store error, a failed round trip to memcached, a
// protocol fault or a key the protocol refuses, is still returned and answered
// with a 500: it is not a rate-limit decision.
package memcachedstore

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"sync/atomic"
	"time"

	celmc "github.com/goceleris/celeris/driver/memcached"
	"github.com/goceleris/celeris/middleware/ratelimit"
)

// maxCASRetries caps the CAS-loop length per Allow/Undo call so
// pathological contention cannot spin indefinitely.
//
// CAS-based rate limiting has an unavoidable contention edge:
// when N goroutines race for a burst of B tokens, losers retry
// through every winning CAS before they see an empty bucket, so
// retries scale with N, not with B. 24 retries absorbs ~20×-burst
// contention without starvation. An exhausted Allow is denied (see Allow):
// a CAS limiter over-throttles under contention but never under-throttles,
// and contention alone never fails an Allow.
const maxCASRetries = 24

// Options configure the memcached-backed rate limit store.
type Options struct {
	// KeyPrefix is prepended to every rate limit key. Default: "rl:".
	KeyPrefix string

	// RPS is the refill rate in tokens per second. Required (> 0).
	RPS float64

	// Burst is the bucket capacity. Required (> 0).
	Burst int

	// TTL is the memcached expiry applied to each bucket key.
	// Default: 2 * (Burst / RPS), minimum 1 minute.
	TTL time.Duration
}

// Store implements [ratelimit.Store] and [ratelimit.StoreUndo].
type Store struct {
	client  *celmc.Client
	prefix  string
	rps     float64
	burst   int
	ttl     time.Duration
	retries atomic.Uint64 // total CAS retries across all calls
	// exhausted counts the Allow calls that used all their CAS attempts and
	// were denied.
	exhausted atomic.Uint64
}

var (
	_ ratelimit.Store     = (*Store)(nil)
	_ ratelimit.StoreUndo = (*Store)(nil)
)

// New constructs a Store. Returns an error on invalid options.
func New(client *celmc.Client, opts Options) (*Store, error) {
	if opts.RPS <= 0 {
		return nil, errors.New("ratelimit/memcachedstore: Options.RPS must be > 0")
	}
	if opts.Burst <= 0 {
		return nil, errors.New("ratelimit/memcachedstore: Options.Burst must be > 0")
	}
	if opts.KeyPrefix == "" {
		opts.KeyPrefix = "rl:"
	}
	if opts.TTL <= 0 {
		opts.TTL = time.Duration(float64(opts.Burst)/opts.RPS*2) * time.Second
		if opts.TTL < time.Minute {
			opts.TTL = time.Minute
		}
	}
	return &Store{
		client: client,
		prefix: opts.KeyPrefix,
		rps:    opts.RPS,
		burst:  opts.Burst,
		ttl:    opts.TTL,
	}, nil
}

// bucketState is encoded to memcached as a fixed 16-byte blob:
// [8 bytes: last (unix nanos, int64 big-endian)][8 bytes: tokens×1e6
// (int64 big-endian)]. Using micro-tokens lets us keep a float-like
// resolution without decoding ASCII on every Allow.
type bucketState struct {
	last   int64
	tokens float64
}

// encodeBucketInto serializes s into dst (must be ≥16 bytes) and returns
// dst[:16]. Accepts a caller-owned buffer so the stack-allocated storage
// doesn't escape to the heap through the returned slice — at the driver
// boundary we pass this via client.AddBytes/CASBytes which take []byte
// directly (no `any` boxing).
func encodeBucketInto(dst []byte, s bucketState) []byte {
	_ = dst[15] // bounds check once
	binary.BigEndian.PutUint64(dst[0:8], uint64(s.last))
	binary.BigEndian.PutUint64(dst[8:16], uint64(int64(s.tokens*1e6)))
	return dst[:16]
}

func decodeBucket(raw []byte) (bucketState, error) {
	if len(raw) != 16 {
		return bucketState{}, fmt.Errorf("ratelimit/memcachedstore: expected 16-byte bucket blob, got %d", len(raw))
	}
	return bucketState{
		last:   int64(binary.BigEndian.Uint64(raw[0:8])),
		tokens: float64(int64(binary.BigEndian.Uint64(raw[8:16]))) / 1e6,
	}, nil
}

// Allow implements [ratelimit.Store]. A call that loses every one of its CAS
// attempts to other callers on the same key is denied (false, 0, a reset time
// one token's refill away, nil) and counted in [Store.ExhaustedTotal]: it did
// not take a token, so the limit still holds, and it is not an error. An error
// is returned only for a fault of the store (the round trip to memcached or its
// reply) or a key the protocol refuses.
func (s *Store) Allow(key string) (bool, int, time.Time, error) {
	ctx := context.Background()
	full := s.prefix + key
	now := time.Now().UnixNano()

	for attempt := 0; attempt <= maxCASRetries; attempt++ {
		item, err := s.client.Gets(ctx, full)
		cas := uint64(0)
		state := bucketState{last: now, tokens: float64(s.burst)}
		if err == nil {
			cas = item.CAS
			if d, derr := decodeBucket(item.Value); derr == nil {
				state = d
			}
		} else if !errors.Is(err, celmc.ErrCacheMiss) {
			return false, 0, time.Time{}, err
		}

		// A retry can read a bucket last written by a caller that started
		// after this call's now. Refilling from the older now and writing
		// last back would let that span be refilled a second time, so the
		// later time wins. Undo does not refill and writes last unchanged.
		if state.last > now {
			now = state.last
		}

		// Refill.
		if elapsed := float64(now-state.last) / 1e9; elapsed > 0 {
			state.tokens += elapsed * s.rps
			if state.tokens > float64(s.burst) {
				state.tokens = float64(s.burst)
			}
		}
		allowed := false
		if state.tokens >= 1 {
			state.tokens--
			allowed = true
		}
		state.last = now

		var buf [16]byte
		blob := encodeBucketInto(buf[:], state)
		if cas == 0 {
			// No existing entry — use AddBytes so another concurrent
			// initializer doesn't overwrite us. AddBytes skips the
			// `any`-interface boxing that would otherwise force buf
			// onto the heap.
			if addErr := s.client.AddBytes(ctx, full, blob, s.ttl); addErr != nil {
				if errors.Is(addErr, celmc.ErrNotStored) {
					// Someone else won the init; retry as an update.
					s.retries.Add(1)
					continue
				}
				return false, 0, time.Time{}, addErr
			}
		} else {
			ok, casErr := s.client.CASBytes(ctx, full, blob, cas, s.ttl)
			if casErr != nil && !isCASRetry(casErr) {
				return false, 0, time.Time{}, casErr
			}
			if !ok {
				s.retries.Add(1)
				continue
			}
		}

		missing := 1 - state.tokens
		if missing < 0 {
			missing = 0
		}
		resetAt := time.Unix(0, now+int64(missing*1e9/s.rps))
		return allowed, int(state.tokens), resetAt, nil
	}

	// Fell through the retry cap: every attempt lost its CAS to another caller
	// on this key. Deny, with a decision and not an error, so the caller gets a
	// 429 and not a 500; nothing was taken from the bucket, so a denial cannot
	// admit more than the limit.
	s.exhausted.Add(1)
	// now was read before up to 25 round trips: take the time again, so the
	// reset time is one token's refill from the moment of the denial.
	if t := time.Now().UnixNano(); t > now {
		now = t
	}
	return false, 0, time.Unix(0, now+int64(1e9/s.rps)), nil
}

// Undo implements [ratelimit.StoreUndo]. Returns one token to the
// bucket, capped at Burst. Uses the same CAS loop as Allow. An Undo that loses
// every attempt returns an error and the token is not returned: the bucket
// stays lower, never higher, so a lost refund cannot admit more than the limit
// (the middleware discards the error).
func (s *Store) Undo(key string) error {
	ctx := context.Background()
	full := s.prefix + key
	for attempt := 0; attempt <= maxCASRetries; attempt++ {
		item, err := s.client.Gets(ctx, full)
		if err != nil {
			if errors.Is(err, celmc.ErrCacheMiss) {
				return nil // nothing to undo
			}
			return err
		}
		state, derr := decodeBucket(item.Value)
		if derr != nil {
			return derr
		}
		state.tokens++
		if state.tokens > float64(s.burst) {
			state.tokens = float64(s.burst)
		}
		var buf [16]byte
		blob := encodeBucketInto(buf[:], state)
		ok, casErr := s.client.CASBytes(ctx, full, blob, item.CAS, s.ttl)
		if casErr != nil && !isCASRetry(casErr) {
			return casErr
		}
		if ok {
			return nil
		}
		s.retries.Add(1)
	}
	return fmt.Errorf("ratelimit/memcachedstore: Undo CAS loop exhausted for key %q", key)
}

// isCASRetry reports whether a failed CAS means "try again" rather than a
// store fault. ErrCASConflict is a lost race: another writer changed the
// bucket between the Gets and the CAS. ErrCacheMiss is the key expiring or
// being evicted in that same window; the next Gets sees the miss and takes
// the first-write path (Allow) or finds nothing to undo (Undo).
func isCASRetry(err error) bool {
	return errors.Is(err, celmc.ErrCASConflict) || errors.Is(err, celmc.ErrCacheMiss)
}

// RetriesTotal returns the number of CAS retries observed since
// construction. Useful for monitoring contention.
func (s *Store) RetriesTotal() uint64 { return s.retries.Load() }

// ExhaustedTotal returns the number of Allow calls since construction that
// lost all their CAS attempts and were denied (see [Store.Allow]). A value that
// grows means a key is raced for by more callers than the store can serve: it
// can be throttled below its limit.
func (s *Store) ExhaustedTotal() uint64 { return s.exhausted.Load() }
