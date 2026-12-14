package middleware_test

import "github.com/goceleris/celeris/internal/testhooks"

// celeris#1575: keep this package's tests on the pooled Context path in a race
// or validation build, as celeris's own suite does (see
// internal/testhooks.ReuseContexts). celeristest's tests run without it.
func init() { testhooks.ReuseContexts.Store(true) }
