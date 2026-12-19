// Package testhooks gives the module's test infrastructure (celeristest,
// and the tests of the middleware) access to the internals of a
// [github.com/goceleris/celeris.Context]. The root package sets every
// variable in its init, so any package that has a *celeris.Context to pass
// in can call them.
//
// testhooks cannot import the root package, which imports it. A parameter
// or result that is a *celeris.Context is therefore typed any, and a
// handler chain is a []any whose elements are celeris.HandlerFunc values.
// A []any is passed as it is, so the chain is neither copied nor boxed on
// the way in; celeristest relies on that to build a Context with no
// allocation. Each hook panics when it is given a value of any other type.
//
// End-user tests use celeristest, whose NewContext, NewContextT and With*
// options build the Context and its Stream, set up the recorder, and
// register the cleanup.
package testhooks

import (
	"log/slog"
	"net"
	"sync/atomic"
	"time"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// ReuseContexts keeps celeris's own test suite on the production path of a
// [github.com/goceleris/celeris.Context] in a race or validation build: the
// Context is pooled and reused, as in every other build. Its default, false,
// is what every other program built with -race or -tags validation gets: a
// Context is never reused, and a method called on it after its handler
// returned panics (celeris#1575).
//
// Only an init function in a _test.go file of this module sets it, before any
// Context is acquired; it is never changed while requests are served. A
// program outside this module cannot import the package, and no environment
// variable or flag reaches it. In a build without either tag nothing reads it.
var ReuseContexts atomic.Bool

var (
	// AcquireContext returns a *celeris.Context from the pool, bound to s.
	AcquireContext func(s *stream.Stream) any

	// ReleaseContext returns a *celeris.Context to the pool, firing its
	// OnRelease callbacks.
	ReleaseContext func(c any)

	// Stream returns the stream of a *celeris.Context, or nil.
	Stream func(c any) *stream.Stream

	// SetStartTime sets the start time of a *celeris.Context.
	SetStartTime func(c any, t time.Time)

	// SetFullPath sets the full path of a *celeris.Context.
	SetFullPath func(c any, path string)

	// SetTrustedNets sets the trusted proxy networks of a *celeris.Context.
	SetTrustedNets func(c any, nets []*net.IPNet)

	// AddParam appends a route parameter to a *celeris.Context.
	AddParam func(c any, key, value string)

	// SetHandlers installs handlers as the handler chain of a
	// *celeris.Context. Each element is a celeris.HandlerFunc. The hook
	// copies the chain, so the caller may reuse handlers afterwards.
	SetHandlers func(c any, handlers []any)

	// SetScheme sets the scheme override of a *celeris.Context.
	SetScheme func(c any, scheme string)

	// LoopStreamWarnEntries returns how many routes the guard of
	// middleware/sse has warned about for logger (the size of its dedupe set).
	LoopStreamWarnEntries func(logger *slog.Logger) int
)
