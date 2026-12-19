# Security Policy

## Supported Versions

| Version  | Supported |
|----------|-----------|
| >= 1.5.0 | Yes       |
| 1.4.x    | No        |
| < 1.4.0  | No        |

Security updates are issued only for the 1.5.x line. The 1.4.x line and
earlier (1.3.x and below) no longer receive fixes, including critical
ones — upgrade to the latest 1.5.x to remain covered.

### v1.5.x Security Improvements

The 1.5.x line is the core-engine performance milestone (io_uring / epoll /
adaptive). Several of its changes are memory-safety or DoS-posture
relevant:

- **io_uring use-after-free hardening under churn**: the io_uring engine
  serializes close behind in-flight completions (cancel-then-release) and
  tags each completion's `user_data` with a 16-bit per-connection
  generation counter. A stale CQE arriving after a socket's slot has been
  recycled is now detected by the generation mismatch and dropped instead
  of being misrouted to the new connection occupying that slot — closing a
  gen-collision window that could cross-wire two connections' buffers or
  corrupt the heap under sustained POST / connection-churn load.

- **H1 parser request-smuggling hardening**: the H1 request parser was
  hardened against request-smuggling vectors and RFC 9110/9112 framing
  violations (conflicting / duplicate `Content-Length`, `Transfer-Encoding`
  vs `Content-Length` ambiguity, malformed chunk framing), so a
  front-end / back-end desync cannot be induced through celeris.

- **Latent data-race / memory-safety fixes**: two races that are
  memory-safety bugs under the Go memory model were closed — a
  `Start` / `Shutdown` race on the server CPU monitor, and the epoll
  async-detach path's `h1State.Detached` flag, now an `atomic.Bool`
  published with a release barrier so a detaching connection cannot be
  observed half-initialized by the engine loop.

- **`middleware/secure` default hardening (behavior change)**:
  `Cross-Origin-Embedder-Policy` (`require-corp`) and `X-Download-Options`
  (`noopen`) are now **off by default** and opt-in, matching Helmet's
  posture. The previous COEP default silently broke cross-origin resources
  without a corresponding security win for most apps; set
  `CrossOriginEmbedderPolicy: "require-corp"` (or `"credentialless"`)
  explicitly where cross-origin isolation is required. The default
  secure-header count drops from 11 to 9 — **audit your deployment if you
  relied on the implicit COEP header**.

- **Go toolchain bump (1.26.3 → 1.26.4)**: every `go.mod` in the repo
  (and the loadgen sub-module) moves to `go 1.26.4` for the stdlib
  security fixes in that patch release; CI pins the explicit patch version
  so a stale runner cache cannot regress.

### v1.4.2 Security Improvements

v1.4.2 ships SSE fan-out (`Broker` + `PreparedEvent`) and the `ReplayStore` types (the Broker records and replays through one since v1.6.0),
WebSocket fan-out (`Hub` + `PreparedMessage`), per-client SSE
`MaxQueueDepth` + `OnSlowClient` policy, an engine-side bind retry
on transient `EADDRINUSE`, and a Go 1.26.3 toolchain bump.
Security-relevant changes:

- **Slow-subscriber DoS posture (SSE)**: `sse.Broker.SubscriberBuffer`
  bounds each subscriber's outbound queue; `sse.BrokerConfig.OnSlowSubscriber`
  decides what happens when a queue fills (`Drop`, `Remove`, or `Close`).
  Without a `BrokerConfig.ReplayStore` the default is `Drop`: it leaves the
  stream coherent (every event is whole), and the event is lost to that
  subscriber. With a store the default is `Close`: the client reconnects from
  before the loss and gets it back, because no event past the hole reaches it
  before it is closed (lossless within the store's retention for a client that
  has received an event; a client cut before its first event has no
  `Last-Event-ID` to resume from, see celeris#1733). A callback that returns
  `Drop` keeps dropping, and a dropped event is not recovered by
  `Last-Event-ID` replay: the next event the subscriber receives moves its
  cursor past it (`Drop` after the client is live stays lossy by contract).
  A reconnecting client is caught up from the store, and the events
  published meanwhile are read from the store too, not queued, so the policy does
  not apply to the catch-up, except to a catch-up that cannot go live. After 32
  reads of the store past the backlog, plus as many reads as the backlog took,
  the policy runs. If the queue overflows
  in the last read (the tail), the first seven times the subscriber goes back to
  the store, and the eighth time in a row the policy runs: `Close` by default, or
  the callback's answer. Per-client
  `sse.Config.MaxQueueDepth` + `OnSlowClient` (`Drop`/`Close`/`Block`)
  sit one layer below for direct `Client.Send` callers. The slow-path
  goroutine fan-out is bounded by `SlowSubscriberConcurrency` so a
  storm of slow callbacks cannot exhaust scheduler resources.

- **Slow-conn DoS posture (WebSocket)**: `websocket.Hub` pairs the
  same model — `OnSlowConn` defaults to `Close` (a dropped WS frame
  would corrupt the message-boundary contract, so eviction is the
  safer default). `MaxConcurrency` caps goroutine pressure on
  fan-out; `Hub.Close` joins every in-flight Broadcast before tearing
  down conns, so shutdown cannot race a still-fanning-out message.
  **Authorization MUST happen before `Hub.Register`**: Hub broadcasts
  go to every registered connection unfiltered. Use
  `Hub.BroadcastFilter` with a pure predicate for per-conn ACL.

- **`PreparedMessage` rejects control opcodes**: control frames are
  bound by RFC 6455 §5.5 to ≤125 bytes and non-fragmented. The
  cache-and-broadcast model can't honor those constraints safely, so
  `NewPreparedMessage` returns `ErrInvalidPreparedOpcode` for
  `OpClose` / `OpPing` / `OpPong`. Use `Conn.WriteControl` per-conn
  for control frames.

- **Replay-store memory bounds (SSE)**: `sse.NewRingBuffer(maxN)` is
  bounded by N. `sse.NewKVReplayStore(KVReplayStoreConfig{TTL: …})`
  is bounded by the supplied TTL — **always set TTL** to prevent
  unbounded growth on a long-running broker. The in-memory ID index
  is also soft-capped via `KVReplayStoreConfig.MaxIndex`. Multi-
  instance ID monotonicity uses `store.Counter` (Redis `INCR`,
  Postgres `RETURNING id`); when the KV doesn't implement Counter,
  the store falls back to a per-process counter and multi-instance
  setups will see ID collisions across instances on reconnect. The KV
  store's `Since` lists only the events this process appended.

- **Engine bind retry on `EADDRINUSE`**: `engine/{epoll,iouring}`
  retry `unix.Bind` up to 9 times with exponential-jittered backoff
  when EADDRINUSE fires on a SO_REUSEPORT-group join. The retry is
  bounded (~½ second worst case) and does not mask a true conflict —
  a persistent EADDRINUSE escapes the budget unchanged with the
  full bind diagnostic attached. Non-EADDRINUSE errors short-circuit
  immediately. The retry only smooths a documented kernel-side bind-
  table race observed when 12+ sockets in a single process race into
  the same SO_REUSEPORT group at startup.

- **Go toolchain bump (1.26.2 → 1.26.3)**: absorbs two stdlib CVEs
  surfaced by govulncheck on the 1.26.2 toolchain:
  - `GO-2026-4971`: panic in `net.Dial` and `net.LookupPort` when
    handling NUL-byte input on Windows.
  - `GO-2026-4918`: infinite loop in `net/http/internal/http2`
    transport on a malformed `SETTINGS_MAX_FRAME_SIZE` from a peer.
  Both are fixed in `net@go1.26.3` / `net/http@go1.26.3`. Every
  go.mod in the repo + the loadgen sub-module pin `go 1.26.3`; CI
  workflows pin the same explicit patch version so a stale runner
  cache cannot regress to 1.26.2.

- **CVE-2023-44487 "HTTP/2 Rapid Reset" mitigation**: unchanged from
  prior versions — `protocol/h2/stream/processor.go::handleRSTStream`
  enforces a sliding 1-second window with a 100 reset/sec rate limit
  and a 200 burst cap; exceeding it triggers GOAWAY with
  `ENHANCE_YOUR_CALM`. The PR does not regress this path; matrix
  spec compliance (`mage spec` / h2spec) re-validates it.

### v1.4.1 Security Improvements

v1.4.1 ships the middleware × driver integration milestone, the dynamic
worker scaler, memcached cluster failover, and a sweep of driver/middleware
hot-path optimizations. Security-relevant changes:

- **`middleware/overload` shedding ladder**: 5-stage controller with CPU
  + queue-depth + tail-latency-EMA signals returns 503 + Retry-After at
  saturation. Designed to keep an overloaded process from cascading into
  total unavailability under DoS-shaped traffic. Defaults are
  conservative; the alloc-budget guard test pins the Normal-stage path
  at zero allocations so the middleware itself cannot become a bottleneck.
- **`middleware/idempotency` lock state machine**: client-supplied
  `Idempotency-Key` header is matched against a `store.SetNXer`-backed
  lock entry; concurrent duplicates while the original is in-flight
  return 409 (no double-execute), and replays serve the cached response
  for the configured TTL. Lock entries are released on handler
  completion or expire after `LockTimeout` so a crashed handler does not
  permanently block the key. Constant-time key comparison via
  `subtle.ConstantTimeCompare`.
- **`middleware/cache` Cache-Control honoring**: by default, response
  `Cache-Control` directives (`no-store`, `private`, `max-age`) cap the
  effective TTL. `Set-Cookie` is excluded from stored headers by default
  to prevent session-cookie leakage between users. `Vary` header
  components are folded into the cache key to prevent cross-user replay
  on shared keys.
- **`middleware/store` unified `KV` interface**: session, csrf, ratelimit,
  cache, idempotency, and JWKS cache all share the same byte-level
  contract. `Prefixed` namespace helper prevents key collisions when a
  single Redis / Postgres instance backs multiple middlewares; without
  it a CSRF token store and a session store could overwrite each other.
  Backed adapters: in-memory LRU (sharded), Redis (`GETDEL` for atomic
  single-use, falls back to `GET+DEL` on Redis < 6.2 via `OldRedisCompat`),
  Postgres (`ON CONFLICT` upsert + background expiry sweep), memcached.
- **`Context.SetHeaderTrust` / `Context.AppendRespHeader`**: new
  fast-path response-header verbs that skip the CRLF / NUL sanitize
  scan. Documented as caller-asserted invariants — used internally by
  `requestid`, `secure`, and `ratelimit` after one-time validation at
  middleware construction. Not for user-supplied input. The full
  `SetHeader` / `AddHeader` verbs continue to sanitize.
- **`auto_cache_statements` default flip**: `Pool.Open` and
  `NewConnector` now default `auto_cache_statements=true` (matching pgx).
  Cached prepared statements are scoped per connection and discarded on
  conn close; no cross-conn leakage. Opt out per DSN with
  `auto_cache_statements=false` for environments that need the
  simple-query semantics (e.g. server-side trigger-driven caches).
- **memcached cluster failover**: `pickNode` successor walk is
  deterministic so a node-down event does not silently route writes to
  a different shard's read-replica. `recordResult` uses a hysteresis
  threshold to prevent thrashing. Stale reads during failover are
  surfaced as transient errors rather than silently served from a
  potentially-stale node.

### v1.4.0 Security Improvements

v1.4.0 introduces the native PostgreSQL, Redis, and memcached drivers
plus H2C upgrade support and the EventLoopProvider plumbing. Security
posture is conservative:

- **TLS not implemented**: `driver/postgres` rejects `sslmode=require /
  verify-ca / verify-full` with `ErrSSLNotSupported` rather than
  silently downgrading. `sslmode=prefer / allow` emit a stderr warning
  before downgrading to plaintext. `driver/redis` rejects `rediss://`
  URLs at `NewClient` time. Until first-class TLS lands, deploy over
  VPC, loopback, or terminate at a sidecar TLS proxy.
- **PG SCRAM-SHA-256 only**: cleartext / MD5 / trust + SCRAM-SHA-256
  (without channel binding) are supported. GSS, SSPI, Kerberos,
  SCRAM-SHA-256-PLUS, and other SASL mechanisms are rejected — no
  silent fallback to a weaker auth path.
- **Driver `WithEngine` deadlock fix**: when an engine's `WorkerLoop`
  does not implement `syncRoundTripper`, drivers fall back to direct
  mode (Go netpoll) instead of deadlocking. Prevents a pool-exhaustion
  DoS on a misconfigured server.
- **H2C upgrade single-token Upgrade enforcement**: RFC 7540 §3.2
  requires `Upgrade: h2c` to be the sole token. Multi-token Upgrade
  headers (e.g. `Upgrade: websocket, h2c`) are disqualified to prevent
  ambiguity attacks against simultaneous WebSocket / H2 negotiation.

## Historical (unsupported)

Per-version security notes for the 1.3.x line and earlier are preserved in the git history of this file (`git log SECURITY.md`). Those releases no longer receive fixes — upgrade to the latest 1.5.x to remain covered.

## Reporting a Vulnerability

If you discover a security vulnerability in celeris, please report it responsibly.

**Do not open a public GitHub issue for security vulnerabilities.**

Preferred channel — **private vulnerability reporting** (enabled on this
repository): open the repository's **Security** tab and choose
**"Report a vulnerability"**, or go directly to
<https://github.com/goceleris/celeris/security/advisories/new>. The report
is visible only to the maintainers, and the resulting advisory, CVE and
credit are handled in the same place.

Alternative channel: email **security@goceleris.dev**.

Either way, please include:

- A description of the vulnerability
- Steps to reproduce (a minimal Go program is ideal)
- Potential impact and the engine(s) affected (std / epoll / io_uring / adaptive)
- Suggested fix (if any)

We will **acknowledge receipt within 72 hours** and aim to provide a fix
within 7 days for critical issues. Fixes ship as a patch release of the
supported line and are announced through a GitHub Security Advisory.

## Scope

This policy covers the core `github.com/goceleris/celeris` module and all in-tree middleware, including:

- HTTP protocol parsing (H1, H2)
- I/O engines (io_uring, epoll, std)
- Request routing, pre-routing middleware (`Server.Pre()`), and context handling
- The net/http bridge adapter
- Response header sanitization (CRLF, null bytes, cookie attributes)
- Connection lifecycle management (Detach, StreamWriter, pool safety)
- Body size enforcement (MaxRequestBodySize across H1, H2, bridge)
- Callback safety (OnExpectContinue, OnConnect, OnDisconnect)
- All in-tree middleware packages (`middleware/`)
- The `middleware/store` unified `KV` substrate plus the bundled adapters
  (in-memory LRU, Redis, Postgres, memcached)
- Native drivers: `driver/postgres`, `driver/redis`, `driver/memcached`
  (wire-protocol parsers, auth handshakes, cluster failover state)
- Sub-module middleware (`middleware/compress`, `middleware/metrics`,
  `middleware/otel`, `middleware/protobuf`)

### Out of Scope

- The deprecated `github.com/goceleris/middlewares` module (archived, retracted)
- Third-party middleware not in this repository
- Application-level vulnerabilities in user code
