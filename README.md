<p align="center">
  <img src=".github/cover.png" alt="celeris — the swift, load-bearing HTTP engine for Go">
</p>

<p align="center">
  <a href="https://github.com/goceleris/celeris/actions/workflows/ci.yml?query=branch%3Amain"><img src="https://github.com/goceleris/celeris/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI status on main"></a>
  <a href="https://codecov.io/gh/goceleris/celeris"><img src="https://codecov.io/gh/goceleris/celeris/graph/badge.svg" alt="Codecov test coverage"></a>
  <a href="https://codspeed.io/goceleris/celeris"><img src="https://img.shields.io/endpoint?url=https://codspeed.io/badge.json" alt="CodSpeed benchmarks"></a>
  <a href="https://scorecard.dev/viewer/?uri=github.com/goceleris/celeris"><img src="https://api.scorecard.dev/projects/github.com/goceleris/celeris/badge" alt="OpenSSF Scorecard"></a>
  <a href="https://github.com/goceleris/celeris/releases/latest"><img src="https://img.shields.io/github/v/release/goceleris/celeris" alt="Latest release"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/goceleris/celeris" alt="Go version from go.mod"></a>
</p>

<p align="center">
  <strong>celeris is a Go HTTP server built on per-core epoll or io_uring event loops, with a route-group and middleware API in the style of Gin and Echo.</strong><br>
  It serves HTTP/1.1 and cleartext HTTP/2, and ships 36 middleware packages and first-party PostgreSQL, Redis and memcached clients (the clients are in beta).
</p>

<p align="center">
  It is for Go developers who want an event-loop server behind a familiar API and run it on Linux. On macOS and Windows it runs on <code>net/http</code>, for development.
</p>

<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="#performance">Performance</a> ·
  <a href="#status-and-stability">Status</a> ·
  <a href="https://goceleris.dev">Documentation</a> ·
  <a href="https://pkg.go.dev/github.com/goceleris/celeris">API reference</a> ·
  <a href="https://github.com/goceleris/celeris/releases/tag/v1.6.0">Release notes</a>
</p>

## Quick start

```
go get github.com/goceleris/celeris@latest
```

```go
package main

import (
	"log"

	"github.com/goceleris/celeris"
)

func main() {
	s := celeris.New(celeris.Config{Addr: ":8080"})
	s.GET("/hello", func(c *celeris.Context) error {
		return c.String(200, "Hello, World!")
	})
	log.Fatal(s.Start())
}
```

Requires Go 1.27.4 or newer. On Linux, celeris runs pinned per-core event loops on epoll (kernel 5.10 or later) or io_uring (5.19 or later); the default `Adaptive` engine starts on epoll and moves to io_uring under sustained load where the kernel allows it. On other systems, or when you choose `Std`, it runs on `net/http`. Handlers run inline on an event loop, so mount a route that blocks on I/O (a database or network call) with `.Async()`. [Engines](https://goceleris.dev/docs/engines) has the details.

Celeris is tested on linux/amd64 and linux/arm64. It also builds for linux/386 and linux/arm, which are not tested regularly.

Use `StartWithContext` for production; when the context is cancelled the server drains in-flight requests up to `ShutdownTimeout` (default 30s). [Graceful shutdown](https://goceleris.dev/docs/graceful-shutdown) describes what a connection gets.

```go
ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
defer stop()

s := celeris.New(celeris.Config{Addr: ":8080", ShutdownTimeout: 15 * time.Second})
s.GET("/hello", func(c *celeris.Context) error { return c.String(200, "Hello, World!") })
if err := s.StartWithContext(ctx); err != nil {
	log.Fatal(err)
}
```

## Why celeris

- **Event loops, not a goroutine per connection.** Pinned per-core loops on Linux; `Std` on `net/http` elsewhere.
- **A familiar API.** Route groups, named parameters, middleware, error-returning handlers, and `celeris.Adapt` to reuse a `net/http` handler.
- **36 middleware packages in the repository.** Authentication, CORS, sessions, rate limiting, caching, compression, Prometheus and OpenTelemetry ([list](https://goceleris.dev/docs/middleware)).
- **Database clients.** PostgreSQL, Redis and memcached, in beta, with no CGo; none of them supports TLS yet, so they cannot connect to a database that requires it (most managed services): use a private network or a local TLS proxy ([#1550](https://github.com/goceleris/celeris/issues/1550), [details](https://goceleris.dev/docs/data-stores)).
- **Streaming.** WebSocket with a fan-out `Hub`, Server-Sent Events with a `Broker`, `StreamWriter` and `Detach`.
- **Allocation discipline.** Request contexts are pooled, and the core request paths are held to zero allocations by tests.
- **Small dependency surface.** The root module depends directly on `golang.org/x/sys` and `golang.org/x/net` only.

## Performance

[figure: hero chart, filled from the cut-commit screen]

*Plaintext GET, 1024 connections, requests per second, best configuration per framework, linux/amd64, run of [figure: run date, filled from the cut-commit screen].*

On plaintext GET with 1024 connections on linux/amd64, celeris's best configuration ranks first of [figure: number of frameworks, filled from the cut-commit screen] frameworks: [figure: margin over the next server, filled from the cut-commit screen] ahead of the next server and [figure: ratio, filled from the cut-commit screen] times `net/http`.

| Requests per second, plaintext GET, 1024 connections | celeris, best configuration | next server overall | `net/http` |
|---|---|---|---|
| linux/amd64 | [figure: filled from the cut-commit screen] | [figure: filled from the cut-commit screen] | [figure: filled from the cut-commit screen] |
| linux/arm64 | [figure: filled from the cut-commit screen] | [figure: filled from the cut-commit screen] | [figure: filled from the cut-commit screen] |

Celeris is not ahead on every row: the full results show where another server is level or ahead, and [Known limits](#known-limits) lists the measured costs against v1.5.11 and a light-load tail-latency gap.

The figures come from a cross-framework benchmark on dedicated x86-64 and arm64 machines, driven by one load generator ([loadgen](https://github.com/goceleris/loadgen)) from a separate host. No tail-latency ranking is claimed from these runs: their latency passes carry a known load-generator limit ([loadgen#102](https://github.com/goceleris/loadgen/issues/102)). [How the numbers are made](https://goceleris.dev/methodology/); [full results and how to read them](https://goceleris.dev/docs/results).

## Status and stability

- **Compatibility.** [GOVERNANCE.md](GOVERNANCE.md#compatibility) says: "From v1.6.0, the supported API is every exported identifier of the packages that have no `internal` element in their import path and are not marked experimental" (the list of packages follows there), and a supported package "does not remove or change an exported identifier, a documented default or documented behaviour in a way that breaks code that uses it as documented. A change that would do so needs a new major version." The exported API is checked in CI against the golden files in [`api/`](api/).
- **Database clients (beta).** The exported API of the PostgreSQL, Redis and memcached clients stays under the compatibility check, but behaviour fixes (what a value scans to, which cases return an error) may land in minor releases and are listed in the release notes. Supported types and gaps per client: [PostgreSQL](https://goceleris.dev/docs/postgres-types), [Redis](https://goceleris.dev/docs/redis-replies), [memcached](https://goceleris.dev/docs/memcached-behavior).
- **Maturity.** celeris is a young project with one maintainer ([MAINTAINERS.md](MAINTAINERS.md)). Benchmark it on your own workload.
- **Testing.** Every pull request runs lint (with the `api/` check), unit, conformance and driver conformance tests, and a build. [probatorium](https://github.com/goceleris/probatorium) separately runs celeris on dedicated x86-64 and arm64 machines against malformed traffic, connection churn and fault injection.

## What's new in v1.6.0

- The first release under the compatibility promise above.
- Upgrading from v1.5.x needs code changes (removed deprecated API, internal packages, new defaults): start with the upgrade guide at the top of the [release notes](https://github.com/goceleris/celeris/releases/tag/v1.6.0).
- `Shutdown` now returns only after the drain on every engine, two ways an HTTP/2 request could crash the process on the native engines are fixed, and the database clients got many fixes for wrong results and hangs.

## Known limits

- **No TLS in the native engines.** celeris has no TLS configuration: the io_uring, epoll and `Adaptive` engines serve cleartext only, `Std` serves HTTPS only from a TLS listener you pass in, and otherwise you terminate TLS in a proxy in front ([#446](https://github.com/goceleris/celeris/issues/446)).
- **Linux is the production platform.** macOS and Windows run the `Std` engine, for development and testing.
- **The database clients are beta** (see Status above), and none of them supports TLS yet: PostgreSQL refuses `sslmode=require` and stricter, Redis refuses a `rediss://` address, and memcached has no TLS and no authentication, so they cannot connect to a database or cache that requires TLS (most managed services); use a private network or a local TLS proxy next to the process ([#1550](https://github.com/goceleris/celeris/issues/1550)).
- **Idle CPU.** An idle server on the native engines (epoll, io_uring and adaptive) uses more CPU than the same server on `net/http` or the `Std` engine.
- **PostgreSQL reads on a native Pool, amd64.** In paired runs on the amd64 benchmark host, a native Pool read ran at 0.983 of v1.5.11 (range 0.979 to 0.999 over the engine configurations), with a p99 about 4 % higher; the `database/sql` read ran at 1.13 of v1.5.11 (faster) and the range read at 1.015 (pair on main; to be re-read). This is the price of ending a cancelled or timed-out query ([#1447](https://github.com/goceleris/celeris/pull/1447)).
- **Memcached client on arm64.** On our arm64 host the memcached driver rows run at 0.66 to 0.84 of fasthttp's; this has stood since v1.5.8, it is not new in v1.6.0, and the database clients are beta ([#857](https://github.com/goceleris/celeris/issues/857)).
- **Simple GET on arm64.** On the arm64 benchmark host, whose CPUs differ in capacity, the median latency of a simple GET was 17 to 50 % higher than v1.5.11's on the epoll and adaptive configurations, at 1 to 4 % more throughput and, in four of the five, a lower p99 (pair on main; to be re-read). Measured; the cause is not isolated, and the loop plan for such hosts ([#1049](https://github.com/goceleris/celeris/pull/1049)) is the suspect.
- **WebSocket echo on arm64.** On the same host, WebSocket echo ran 12 to 18 % faster than v1.5.11 on all eight engines, with a p99 10 to 29 % higher (median 19 %) (pair on main; to be re-read). Measured; the cause is not isolated, and the same loop plan ([#1049](https://github.com/goceleris/celeris/pull/1049)) is the suspect.
- **The amd64 request path.** On our amd64 host, simple GET is about 0.98 of v1.5.11 (pair on main; to be re-read); about 1 point of that is the busy-poll default: v1.5.x always set `SO_BUSY_POLL` to 50 us on accepted sockets and v1.6.0 does not (`Config.SocketBusyPoll`, default 0; see [Tuning](https://goceleris.dev/docs/performance#worker-and-buffer-knobs) and the upgrade notes in the [release notes](https://github.com/goceleris/celeris/releases/tag/v1.6.0)). WebSocket echo is about 2 % below v1.5.11 on our amd64 host (0.98, and 0.99 for large messages, each the median over the eight engine configurations; pair on main; to be re-read), while on our arm64 host it ran 12 to 18 % faster (previous line); there is no single cause: it is spread over many small additions.
- **A client that reads nothing of an SSE or WebSocket stream ends it only when the kernel's send buffer for the connection is full.** One 4 KB event every 100 ms ended the stream after 46.6 s and, on epoll, one a second after 448 s, in one container with the default `tcp_wmem`; `Config.SocketSendBuf` bounds it on the native engines, and a bound that does not depend on the buffer is planned ([#1512](https://github.com/goceleris/celeris/issues/1512)), see [#888](https://github.com/goceleris/celeris/issues/888).
- **Light-load tail latency.** At light load the native engines' WebSocket echo p99 was about twice the `Std` engine's in two arm64 measurements ([#1318](https://github.com/goceleris/celeris/issues/1318), [#1380](https://github.com/goceleris/celeris/issues/1380)); not measured for HTTP. Where tail latency at light load matters more to you than peak throughput, use the `Std` engine.

The full list for v1.6.0, with issue links, is in [Known limits in v1.6.0](https://goceleris.dev/docs/known-limits).

## Contributing and governance

See [CONTRIBUTING.md](CONTRIBUTING.md) to contribute, and [GOVERNANCE.md](GOVERNANCE.md) for roles, releases and the compatibility promise. Related projects: [loadgen](https://github.com/goceleris/loadgen), [probatorium](https://github.com/goceleris/probatorium) and [docs](https://github.com/goceleris/docs) (the source of [goceleris.dev](https://goceleris.dev)).

## License

[Apache License 2.0](LICENSE)
