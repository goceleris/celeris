package celeris

import (
	"slices"
	"strings"

	"github.com/goceleris/celeris/internal/ctxkit"
)

// A stream route is one whose own handler runs a stream for as long as it
// lasts (sse.New). Over HTTP/2 nothing hands such a stream to a goroutine, so
// the processor runs it on the h2 worker pool, as it does for a route marked
// Async (celeris#1505). The mark is read for HTTP/2 only: over HTTP/1 the
// handler hands the connection over itself, so the route's async flag, the
// server's async dispatch and every other route are left as they are.

// streamRouteKey names a route in router.streamRoutes.
type streamRouteKey struct{ method, path string }

// noteStreamRoute records, as the route method+path is registered, whether it
// is a stream route: handlers are the ones the caller passed for the route (not
// the server's or a group's middleware) and the last of them is a stream
// handler. A function of the caller's own that calls one is not. An explicit
// group .Async() or .Sync() (as) is the answer itself and gets no mark. A
// repeat registration replaces the handler, so it replaces the mark as well.
func (r *router) noteStreamRoute(method, path string, as asyncSetting, handlers []HandlerFunc) {
	key := streamRouteKey{method, path}
	if as != asyncDefault || len(handlers) == 0 || !ctxkit.IsStreamHandler(handlers[len(handlers)-1]) {
		delete(r.streamRoutes, key)
		return
	}
	if r.streamRoutes == nil {
		r.streamRoutes = make(map[streamRouteKey]struct{})
	}
	r.streamRoutes[key] = struct{}{}
	// The literal start of the pattern: a request path that does not begin
	// with it cannot be this route's.
	prefix := path
	if i := strings.IndexAny(path, ":*"); i >= 0 {
		prefix = strings.TrimSuffix(path[:i], "/")
	}
	if !slices.Contains(r.streamPrefixes, prefix) {
		r.streamPrefixes = append(r.streamPrefixes, prefix)
	}
}

// isStreamRoute reports whether the route method+fullPath is a stream route.
func (r *router) isStreamRoute(method, fullPath string) bool {
	_, ok := r.streamRoutes[streamRouteKey{method, fullPath}]
	return ok
}

// h2RouteAsync is routeAsync as the HTTP/2 processor asks it: a stream route
// is async as well. path carries no query string.
func (r *router) h2RouteAsync(method, path string) bool {
	if r.hasAsyncRoutes() && r.routeAsync(method, path) {
		return true
	}
	return r.matchesStreamRoute(method, path)
}

// matchesStreamRoute reports whether method+path resolves to a stream route.
// A request whose path begins no stream route's pattern costs a string compare
// for each distinct pattern start, and no route lookup.
func (r *router) matchesStreamRoute(method, path string) bool {
	if len(r.streamRoutes) == 0 {
		return false
	}
	clean := cleanPath(path)
	if !slices.ContainsFunc(r.streamPrefixes, func(p string) bool { return strings.HasPrefix(clean, p) }) {
		return false
	}
	var params Params
	handlers, fullPath, _ := r.find(method, path, &params)
	if handlers == nil && method == "HEAD" {
		method = "GET"
		handlers, fullPath, _ = r.findHEADAsGET(path, &params, 0)
	}
	return handlers != nil && r.isStreamRoute(method, fullPath)
}
