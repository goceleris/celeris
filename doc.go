// Package celeris is a high-performance HTTP server with dual-architecture
// I/O (io_uring + epoll) and a high-level API for routing and request handling.
//
// Create a server with [New], register routes with the verb methods
// ([Server.GET], [Server.POST], …), and serve with [Server.Start] (or
// [Server.StartWithContext] for graceful shutdown). Routes support static
// paths, named parameters (:id) and catch-all wildcards (*path).
//
//	s := celeris.New(celeris.Config{Addr: ":8080"})
//	s.GET("/users/:id", func(c *celeris.Context) error {
//	    return c.JSON(200, map[string]string{"id": c.Param("id")})
//	})
//	log.Fatal(s.Start())
//
// Handlers have the signature [HandlerFunc] (func(*[Context]) error) and
// receive a pooled *[Context] that carries the request and response: params
// ([Context.Param]), query/form/body parsing ([Context.Query],
// [Context.Bind]), and typed responses ([Context.JSON], [Context.String],
// [Context.File], [Context.StreamReader]). Do not retain a *[Context] after the
// handler returns; use [Context.BodyCopy] to keep body bytes alive.
//
// The request strings a Context returns ([Context.Method], [Context.Path],
// [Context.Header], [Context.Param], [Context.Query], [Context.Cookie],
// [Context.Host], [Context.ClientIP], [Context.RawQuery] and the strings
// derived from them) are valid until the handler returns. On [Epoll],
// [IOUring] and [Adaptive] HTTP/1.1 they are views of the connection's
// receive buffer, which the engine reuses for the connection's next request
// and, once the connection closes, for another connection. Compare and read
// them freely during the request; copy one with [strings.Clone] before
// anything keeps it past the handler: a map key or cache entry, a goroutine
// or channel, a closure, a log record a handler may keep, a metric label or
// a span attribute. A kept view later reads other request bytes, possibly
// another client's. [Context.Detach] and [Context.Hijack] copy the values
// the Context holds; see their docs for what they cannot copy.
//
// Group routes with [Server.Group], attach middleware with [Server.Use],
// [RouteGroup.Use] or [Route.Use], and return [HTTPError] (via [NewHTTPError])
// for HTTP-status errors. The in-tree middleware/* packages (logger, recovery,
// cors, compress, …) supply ready-made [HandlerFunc] middleware.
//
// # Routing
//
// A request takes the most specific route that matches: a static segment
// before a named parameter, and a named parameter before a catch-all, whatever
// the order the routes were registered in. A request that a more specific route
// starts to match and does not complete falls back to the next one, so with
// /users/settings, /users/search and /users/:id registered, /users/se is
// answered by /users/:id with id "se". A parameter and a catch-all at one
// position (/w/:id and /w/*rest) are both kept, whatever their names and the
// order of registration: the parameter is tried first and the catch-all answers
// what the parameter's routes do not.
//
// Rules of the path syntax that hold in every case:
//
// A parameter whose position already holds a parameter of another name in a
// route of the same method (/u/:id/:x, then /u/:name/static) panics at
// registration with a message that names both routes, so a static segment wins
// over a parameter whatever the order of registration; routes that use one
// name (/u/:id and /u/:id/a) are fine.
//
// Repeated slashes in a request path are collapsed first and a trailing slash
// is never removed, so /users/42// is /users/42/, which a route registered as
// /users/:id does not match.
//
// A catch-all value is the rest of the path with its leading slash:
// /files/*rest answers /files/a/b with "/a/b" and /files/ with "/", and /*all
// answers / with "/".
//
// A pattern with a repeated slash (/h//x, also as a group prefix joined to a
// path) is refused at registration with a panic that names it, because
// repeated slashes in a request are collapsed before the lookup and no request
// could reach it.
//
// A catch-all is a whole last segment (/files/*rest): a pattern with one inside
// a segment (/m/x*mid) is refused at registration with a panic that names it.
//
// Server.Any and RouteGroup.Any check every method before they register the
// first, so a refused pattern registers nothing.
//
// Registering a route that already exists (the same method and pattern, or a
// catch-all at the same position under another name) replaces the earlier
// handler and logs a warning; a replaced catch-all takes the new name, so
// /f/*a followed by /f/*b answers with the parameter "b".
//
// A group prefix and the path or sub-group prefix registered under it meet in
// one slash: with s.Group("/h/"), GET("/x") and GET("x") both register /h/x, as
// s.Group("/h").GET("/x") does. A path that ends in "/" keeps it, so a
// group's GET("/") registers /h/.
//
// By default handlers run inline on the I/O worker; mark I/O-bound routes with
// [Route.Async] (or flip the default via [Config.AsyncHandlers]) to dispatch
// them on a per-connection goroutine. An inline handler must not call
// [runtime.Goexit] (t.FailNow, t.Fatal and t.SkipNow in a test's handler do):
// on the native engines it ends the event loop the handler runs on; see
// [Route.Sync].
//
// On Linux, [Config.Engine] selects between [IOUring], [Epoll], [Adaptive] and
// [Std]; other platforms run [Std] only. [Config.Protocol] selects [HTTP1],
// [H2C] or [Auto] (HTTP/1.1 + h2c). [Server.Collector] exposes per-request
// metrics. Test handlers with the github.com/goceleris/celeris/celeristest
// helpers.
//
// # Documentation
//
// Full guides, tutorials and examples: https://goceleris.dev/docs
// Start here: https://goceleris.dev/docs/getting-started
package celeris
