<p align="center">
  <img src=".github/cover.png" alt="celeris, the swift, load-bearing HTTP engine for Go">
</p>

<p align="center">
  <a href="https://github.com/goceleris/celeris/actions/workflows/ci.yml?query=branch%3Amain"><img src="https://github.com/goceleris/celeris/actions/workflows/ci.yml/badge.svg?branch=main" alt="CI status on main"></a>
  <a href="https://codecov.io/gh/goceleris/celeris"><img src="https://codecov.io/gh/goceleris/celeris/graph/badge.svg" alt="Codecov test coverage"></a>
  <a href="https://codspeed.io/goceleris/celeris"><img src="https://img.shields.io/endpoint?url=https://codspeed.io/badge.json" alt="CodSpeed continuous benchmarks"></a>
  <a href="https://scorecard.dev/viewer/?uri=github.com/goceleris/celeris"><img src="https://api.scorecard.dev/projects/github.com/goceleris/celeris/badge" alt="OpenSSF Scorecard"></a>
  <a href="https://www.bestpractices.dev/projects/15387"><img src="https://www.bestpractices.dev/projects/15387/badge" alt="OpenSSF Best Practices"></a>
  <a href="https://pkg.go.dev/github.com/goceleris/celeris"><img src="https://pkg.go.dev/badge/github.com/goceleris/celeris.svg" alt="Go Reference"></a>
  <a href="https://github.com/goceleris/celeris/releases/latest"><img src="https://img.shields.io/github/v/release/goceleris/celeris" alt="Latest release"></a>
  <a href="go.mod"><img src="https://img.shields.io/github/go-mod/go-version/goceleris/celeris" alt="Go version from go.mod"></a>
  <a href="LICENSE"><img src="https://img.shields.io/github/license/goceleris/celeris" alt="License: Apache-2.0"></a>
</p>

<p align="center">
  celeris is a Go HTTP server with its own epoll and io_uring event loops on Linux, behind a route and middleware API like Gin's and Echo's.<br>
  It serves HTTP/1.1 and cleartext HTTP/2, and on macOS and Windows it runs on <code>net/http</code>, for development.
</p>

<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="#performance">Performance</a> ·
  <a href="#status-and-stability">Status</a> ·
  <a href="#known-limits">Known limits</a> ·
  <a href="https://goceleris.dev">Documentation</a> ·
  <a href="https://pkg.go.dev/github.com/goceleris/celeris">API reference</a> ·
  <a href="https://github.com/goceleris/celeris/releases/tag/v1.6.0">Release notes</a>
</p>

## Quick start

Add the module to your project:

```sh
go get github.com/goceleris/celeris@latest
```

This server answers `GET /hello` on port 8080:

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

Run it with `go run .`, and `curl localhost:8080/hello` prints `Hello, World!`.

celeris needs Go 1.27.4 or later. On Linux the default engine is `Adaptive`, which by default starts on epoll. It moves to io_uring when many connections are open, where the kernel and the memlock limit allow it.

`Epoll` needs Linux 5.10 or later and `IOUring` 5.19 or later. On other systems, or with `Std`, celeris runs on `net/http`. On the Linux engines a handler runs on an event loop, so mount a route that waits on a database or the network with `.Async()`. [Engines](https://goceleris.dev/docs/engines) has the details.

Celeris is tested on linux/amd64 and linux/arm64. It also builds for linux/386 and linux/arm, which are not tested regularly.

In production, start the server with a context that a signal cancels. This version also imports `context`, `os`, `os/signal`, `syscall` and `time`:

```go
func main() {
	ctx, stop := signal.NotifyContext(context.Background(),
		os.Interrupt, syscall.SIGTERM)
	defer stop()

	s := celeris.New(celeris.Config{
		Addr:            ":8080",
		ShutdownTimeout: 15 * time.Second,
	})
	s.GET("/hello", func(c *celeris.Context) error {
		return c.String(200, "Hello, World!")
	})
	if err := s.StartWithContext(ctx); err != nil {
		log.Fatal(err)
	}
}
```

On `SIGTERM` the server stops accepting connections, finishes the requests in flight and returns. `ShutdownTimeout` is the deadline for that, 30 seconds unless you set it. [Graceful shutdown](https://goceleris.dev/docs/graceful-shutdown) says what each connection gets.

## Why celeris

- Event loops on Linux: each serves many connections and runs inline handlers. The default is one loop per CPU, and fewer on big.LITTLE hosts.
- A familiar API: route groups, named parameters, middleware and handlers that return errors. `celeris.Adapt` reuses a `net/http` handler.
- 36 middleware packages in the repository, among them authentication, CORS, sessions, rate limiting, caching, compression, Prometheus and OpenTelemetry. [Browse the list](https://goceleris.dev/docs/middleware).
- PostgreSQL, Redis and memcached clients, in beta and without CGo, that can run on the server's event loops. [Read about them](https://goceleris.dev/docs/data-stores).
- Streaming: WebSocket, in beta, with a fan-out `Hub`, server-sent events with a `Broker`, `StreamWriter` and `Detach`.
- A small footprint: the root module depends directly on `golang.org/x/sys` and `golang.org/x/net` only, and tests hold its pooled request context to zero allocations.

## Performance

[figure: hero chart, filled from the cut-commit screen]

The chart and the table show plaintext GET with 1024 connections, in requests per second, for the best configuration of each web framework. Libraries are not ranked. The amd64 run is dated [figure: run date, filled from the cut-commit screen].

On linux/amd64, celeris's best configuration ranks [figure: rank, filled from the cut-commit screen] of [figure: number of web frameworks, filled from the cut-commit screen] web frameworks. It serves [figure: ratio to net/http, filled from the cut-commit screen] times the requests of `net/http`. Its difference to the next web framework is [figure: margin to the next web framework, filled from the cut-commit screen].

| Platform | celeris, best configuration | next web framework | `net/http` |
|---|---|---|---|
| linux/amd64 | [figure: filled from the cut-commit screen] | [figure: filled from the cut-commit screen] | [figure: filled from the cut-commit screen] |
| linux/arm64 | [figure: filled from the cut-commit screen] | [figure: filled from the cut-commit screen] | [figure: filled from the cut-commit screen] |

The benchmark runs on dedicated x86-64 and arm64 machines, with [loadgen](https://github.com/goceleris/loadgen) on a separate host. These figures are throughput and rank no server by latency. Read [how they are made](https://goceleris.dev/methodology) and [the full results](https://goceleris.dev/benchmarks), which cover the other scenarios.

## Status and stability

- Compatibility: from v1.6.0, the promise in [GOVERNANCE.md](GOVERNANCE.md#compatibility) covers the exported API outside `internal` packages, except packages marked experimental or beta. A minor or patch release does not break code that uses that API as documented, with the exceptions of the Go 1 promise. CI [checks the exported API](api/).
- Beta: the PostgreSQL, Redis and memcached clients and `middleware/websocket`. Their API and behaviour may change in a minor release, and the release notes list every change. Middleware stores that take a beta type follow the same level.
- Supported types: each client has a page, for [PostgreSQL](https://goceleris.dev/docs/postgres-types), [Redis](https://goceleris.dev/docs/redis-replies) and [memcached](https://goceleris.dev/docs/memcached-behavior).
- Maturity: celeris is a young project with [one maintainer](MAINTAINERS.md). Benchmark it with your own workload.
- Testing: each pull request to `main` gets lint, tests, conformance suites and a build. Separately, [probatorium](https://github.com/goceleris/probatorium) runs celeris on dedicated x86-64 and arm64 machines against malformed traffic, connection churn and faults. See [where its results are](https://github.com/goceleris/probatorium#where-the-latest-results-live).

## What's new in v1.6.0

- The first release under the compatibility promise above.
- Code written for v1.5.x needs changes: deprecated API is gone, the engine, protocol and codec packages are internal, and some defaults differ. Start with the [upgrade guide](https://goceleris.dev/docs/upgrading).
- The engines and the database clients have many correctness fixes. The [release notes](https://github.com/goceleris/celeris/releases/tag/v1.6.0) list the changes.

## Known limits

These can change whether you adopt celeris. The documentation's [Known limits](https://goceleris.dev/docs/known-limits) page lists more, each with its issue.

- The Linux engines serve cleartext only. For HTTPS, put a proxy in front, or give a TLS listener to a `Std` server. [#446](https://github.com/goceleris/celeris/issues/446)
- Linux is the production platform. macOS and Windows run the `Std` engine, for development and testing.
- The database clients have no TLS. PostgreSQL refuses `sslmode=require` and stricter, Redis refuses a `rediss://` address, and memcached has no TLS option. Use a private network or a local TLS proxy. [#1550](https://github.com/goceleris/celeris/issues/1550)
- At light load, tail latency on the Linux engines can be higher than on `Std`. Where that matters more than throughput, use `Std`.

## Contributing and governance

[CONTRIBUTING.md](CONTRIBUTING.md) says how to contribute, and [GOVERNANCE.md](GOVERNANCE.md) sets out roles, releases and the compatibility promise. Related projects are [loadgen](https://github.com/goceleris/loadgen), [probatorium](https://github.com/goceleris/probatorium) and [docs](https://github.com/goceleris/docs), the source of [goceleris.dev](https://goceleris.dev).

## License

[Apache License 2.0](LICENSE)
