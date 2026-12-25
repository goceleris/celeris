// Package idempotency implements the HTTP Idempotency-Key pattern.
//
// When a request carries an Idempotency-Key header, the middleware
// attempts to acquire an atomic lock on the key via [store.SetNXer].
// The first request to acquire the lock runs the handler, persists the
// response under the same key, and releases the lock. Subsequent
// requests with the same key replay the stored response.
// When the first response cannot be given again (it was streamed, or the
// handler took over the connection), a retry gets OnConflict.
//
// Concurrent duplicates that arrive while the original is still
// in-flight return 409 Conflict (configurable via [Config.OnConflict]).
// A handler that returns an error or panics releases the lock, so the
// client can retry, also when it had already sent its response. A handler
// that took over the connection keeps the key. A process that dies with the
// lock held leaks it; the lock expires after [Config.LockTimeout] so the next
// request can retry.
//
// When [Config.BodyHash] is enabled, the request body hash is stored
// alongside the response; mismatches on replay return 422
// Unprocessable Entity to catch clients that reuse a key with
// different payloads.
package idempotency

import (
	"crypto/sha256"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/ctxkit"
	"github.com/goceleris/celeris/middleware/internal/errheader"
	"github.com/goceleris/celeris/middleware/store"
)

// wire format versions
const (
	entryLocked    byte = 1
	entryCompleted byte = 2
)

// lockNonceCounter ensures distinct lock nonces per process.
var lockNonceCounter atomic.Uint64

// New returns an idempotency middleware.
func New(config ...Config) celeris.HandlerFunc {
	cfg := defaultConfig
	if len(config) > 0 {
		cfg = config[0]
	}
	cfg = applyDefaults(cfg)
	if cfg.Store == nil {
		cfg.Store = NewMemoryStore()
	}

	var skip celeris.SkipHelper
	skip.Init(cfg.SkipPaths, cfg.Skip)

	methods := make(map[string]struct{}, len(cfg.Methods))
	for _, m := range cfg.Methods {
		methods[strings.ToUpper(m)] = struct{}{}
	}

	onConflict := cfg.OnConflict
	if onConflict == nil {
		onConflict = func(c *celeris.Context) error {
			return refuse(c, 409)
		}
	}

	// Pre-lowercased header name — c.Header's fast-path fires without
	// allocating on every request that hits the idempotency path.
	keyHeaderLower := strings.ToLower(cfg.KeyHeader)

	return func(c *celeris.Context) error {
		if skip.ShouldSkip(c) {
			return c.Next()
		}
		if _, ok := methods[strings.ToUpper(c.Method())]; !ok {
			return c.Next()
		}
		key := c.Header(keyHeaderLower)
		if key == "" {
			return c.Next()
		}
		if !validKey(key, cfg.MaxKeyLength) {
			return refuse(c, 400)
		}

		ctx := c.Context()

		// Compute body hash if enabled — needed for replay mismatch check.
		var bodyHash [32]byte
		if cfg.BodyHash {
			body := c.Body()
			if len(body) > cfg.MaxBodyBytes {
				return refuse(c, 413)
			}
			bodyHash = sha256.Sum256(body)
		}

		// Check for completed entry first.
		if raw, err := cfg.Store.Get(ctx, key); err == nil && len(raw) > 0 {
			kind := raw[0]
			payload := raw[1:]
			switch kind {
			case entryCompleted:
				// Verify body hash when present.
				if cfg.BodyHash && len(payload) >= 32 {
					storedHash := payload[:32]
					if string(storedHash) != string(bodyHash[:]) {
						return refuse(c, 422)
					}
					payload = payload[32:]
				}
				rep, derr := store.DecodeResponse(payload)
				if derr == nil {
					c.Abort()
					return replay(c, rep, onConflict)
				}
				// Corrupt entry — best-effort cleanup and fall through
				// so the handler runs.
				_ = cfg.Store.Delete(ctx, key)
			case entryLocked:
				return onConflict(c)
			}
		} else if err != nil && !errors.Is(err, store.ErrNotFound) {
			// Store transport error — let the request through to avoid
			// 5xx avalanche; the client can retry.
			return c.Next()
		}

		// Attempt to acquire the lock. Build the 17-byte payload in a
		// single allocation (1 status byte + 16-byte nonce) instead of
		// making a 16-byte nonce and then append-copying it — saves one
		// alloc per attempt.
		lockPayload := makeLockPayload()
		acquired, err := cfg.Store.SetNX(ctx, key, lockPayload, cfg.LockTimeout)
		if err != nil {
			return c.Next()
		}
		if !acquired {
			// Another request got here first. Check once if it has
			// already completed; otherwise conflict.
			if raw, gerr := cfg.Store.Get(ctx, key); gerr == nil && len(raw) > 0 && raw[0] == entryCompleted {
				payload := raw[1:]
				if cfg.BodyHash && len(payload) >= 32 {
					if string(payload[:32]) != string(bodyHash[:]) {
						return refuse(c, 422)
					}
					payload = payload[32:]
				}
				rep, derr := store.DecodeResponse(payload)
				if derr == nil {
					c.Abort()
					return replay(c, rep, onConflict)
				}
			}
			return onConflict(c)
		}

		// Leader path — run the handler and capture its response.
		c.BufferResponse()
		// A handler that flushes its own answer is replayed too.
		ctxkit.KeepSent(c)
		// keep leaves the key taken for as long as a response would be
		// stored: a retry gets OnConflict and the handler does not run again.
		// It is the lock entry, which every version answers that way.
		keep := func() { _ = cfg.Store.Set(ctx, key, lockPayload, cfg.TTL) }
		// A handler that panics releases the lock as one that returns an
		// error does, so the client can retry at once instead of getting
		// 409 until LockTimeout; the panic continues unchanged
		// (celeris#921). Not one that had taken the connection over.
		ran := false
		defer func() {
			if ran {
				return
			}
			if ctxkit.ResponseOutcome(c) == ctxkit.Taken {
				keep()
			} else {
				_ = cfg.Store.Delete(ctx, key)
			}
		}()
		chainErr := c.Next()
		ran = true

		// What a retry can be given. The stored status is the one the client
		// gets, and 0, which no response goes out with, marks a handler that
		// wrote nothing.
		var (
			status  int
			ct      string
			hs      [][2]string
			body    []byte
			noReply bool // there is no whole response to give again
		)
		outcome := ctxkit.ResponseOutcome(c)
		switch outcome {
		case ctxkit.Held:
			status = ctxkit.WireStatus(c.ResponseStatus())
			ct, hs, body = c.ResponseContentType(), c.ResponseHeaders(), c.ResponseBody()
		case ctxkit.Sent:
			// Make this case noReply's to answer a flushed response with
			// OnConflict instead of replaying it.
			status, ct, hs, body = ctxkit.SentResponse(c)
			status = ctxkit.WireStatus(status)
		case ctxkit.Unwritten:
			// As pre-routing middleware this returns before the route's
			// handler has run.
			noReply = ctxkit.PreRouting(c)
			hs = c.ResponseHeaders()
			ct, body = c.ResponseContentType(), c.ResponseBody()
		case ctxkit.Gone, ctxkit.Taken:
			noReply = true
		}

		switch {
		case outcome == ctxkit.Taken:
			// Whatever the handler returned: the client has had its answer
			// some other way, and running it again would act twice.
			keep()
			// With nothing buffered there is nothing to flush, and
			// FlushResponse's ErrResponseWritten would mark a detached
			// request failed and cut its stream.
			if ctxkit.TakenUnbuffered(c) {
				return chainErr
			}
		case chainErr != nil:
			// Handler errored — release the lock so the client can retry.
			_ = cfg.Store.Delete(ctx, key)
		case noReply:
			keep()
		case len(body) > cfg.MaxBodyBytes:
			// Body too large to replay — release lock and pass through
			// without caching the response.
			_ = cfg.Store.Delete(ctx, key)
		default:
			enc := store.EncodedResponse{Status: status, Headers: storedHeaders(hs, ct, len(body) > 0), Body: body}
			encoded := enc.Encode()

			var payload []byte
			if cfg.BodyHash {
				payload = make([]byte, 1+32+len(encoded))
				payload[0] = entryCompleted
				copy(payload[1:], bodyHash[:])
				copy(payload[1+32:], encoded)
			} else {
				payload = make([]byte, 1+len(encoded))
				payload[0] = entryCompleted
				copy(payload[1:], encoded)
			}
			// Persist completed entry before flushing the wire so a concurrent
			// follower that wakes mid-flight sees the completed state.
			_ = cfg.Store.Set(ctx, key, payload, cfg.TTL)
		}

		if ferr := c.FlushResponse(); ferr != nil && chainErr == nil {
			return ferr
		}
		return chainErr
	}
}

// makeLockPayload returns [entryLocked | 16-byte nonce] in one 17-byte
// allocation. The 16-byte nonce combines the process counter with the
// current nanosecond — not cryptographically secure; exists only to
// make lock entries human-distinguishable in debug logs.
func makeLockPayload() []byte {
	n := lockNonceCounter.Add(1)
	out := make([]byte, 17)
	out[0] = entryLocked
	nano := uint64(time.Now().UnixNano())
	for i := 0; i < 8; i++ {
		out[1+i] = byte(n >> (i * 8))
		out[9+i] = byte(nano >> (i * 8))
	}
	return out
}

// validKey returns true if key is 1..maxLen printable ASCII.
func validKey(key string, maxLen int) bool {
	if key == "" || len(key) > maxLen {
		return false
	}
	for i := 0; i < len(key); i++ {
		c := key[i]
		if c < 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}

// storedHeaders returns the headers to store for a completed response: hs, behind
// the response's content type, ct (c.ResponseContentType).
//
// The content type of a response written with c.String, c.JSON, c.Blob and
// the like is not among c.ResponseHeaders: the response buffer keeps it
// apart and c.Blob puts it on the wire itself. It is stored as a content-type
// header, which replay reads back. It goes ahead of hs so that a content-type
// header the handler set itself still wins, as it did.
//
// An empty ct is stored too when there is a body (c.Blob(code, "", data)), so
// that replay can tell a body written with an empty type from an entry that
// stores no type at all (celeris#1280).
func storedHeaders(hs [][2]string, ct string, hasBody bool) [][2]string {
	if ct == "" && !hasBody {
		return hs
	}
	out := make([][2]string, 0, len(hs)+1)
	out = append(out, [2]string{"content-type", ct})
	return append(out, hs...)
}

// replay writes a stored response. The content type the handler wrote is stored
// as a content-type header (see storedHeaders) and is replayed as it was sent.
//
// Entries written by an earlier version store none of it. Such an entry is
// replayed as before, as application/octet-stream, when it has a body: a body
// stored with no content-type header at all is one of those. An entry with no
// type and no body is a response that had neither (a NoContent, a 204): it is
// replayed as a NoContent, not as an empty application/octet-stream Blob
// (celeris#1280).
func replay(c *celeris.Context, rep store.EncodedResponse, onConflict celeris.HandlerFunc) error {
	// Status 0 with no body is a handler that wrote nothing. With a body it is
	// an entry an earlier version stored for a response that was written.
	unwritten := rep.Status == 0 && len(rep.Body) == 0
	// As pre-routing middleware this never holds the route handler's response,
	// and writing nothing would leave the client with no response at all. The
	// key has been used and there is nothing to replay: a conflict.
	if unwritten && ctxkit.PreRouting(c) {
		return onConflict(c)
	}
	ct, typed := "", false
	for i, h := range rep.Headers {
		// Keys stored via c.SetHeader were already lowercased at capture
		// time (see cache.go's same optimization); skip EqualFold.
		if h[0] == "content-type" {
			ct, typed = h[1], true
			continue
		}
		// A header the response carried more than once is replayed as often.
		if slices.ContainsFunc(rep.Headers[:i], func(p [2]string) bool { return p[0] == h[0] }) {
			c.AddHeader(h[0], h[1])
		} else {
			c.SetHeader(h[0], h[1])
		}
	}
	if !typed && len(rep.Body) > 0 {
		ct = "application/octet-stream"
	}
	// The replay of a handler that wrote nothing writes nothing too, and the
	// server answers it as it answered the first request.
	if unwritten {
		if typed {
			c.SetHeader("content-type", ct)
		}
		return nil
	}
	status := ctxkit.WireStatus(rep.Status)
	if ct == "" && len(rep.Body) == 0 {
		return c.NoContent(status)
	}
	return c.Blob(status, ct, rep.Body)
}

// refuse answers a request the middleware does not run, with status and no body.
func refuse(c *celeris.Context, status int) error {
	errheader.Drop(c)
	return c.AbortWithStatus(status)
}
