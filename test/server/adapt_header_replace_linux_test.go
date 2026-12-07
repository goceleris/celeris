//go:build linux

package celeris_test

import "testing"

// The native engines write the response headers themselves (HTTP/1.1 and
// HTTP/2 each have their own writer, and the adaptive engine switches between
// epoll and io_uring): a header an adapted handler sets replaces the
// middleware's on each of them. The std engine's cell is in
// adapt_header_replace_test.go.
func TestAdaptHeaderReplacesOnTheNativeEngines(t *testing.T) {
	for _, e := range engines761 {
		if e.name == "std" {
			continue
		}
		t.Run(e.name, func(t *testing.T) {
			addr := startServer421(t, e.eng, adaptHdrRoutes)
			t.Run("h1", func(t *testing.T) { checkAdaptHdrH1(t, addr) })
			t.Run("h2", func(t *testing.T) { checkAdaptHdrH2(t, addr) })
		})
	}
}
