//go:build linux

package celeris_test

import "testing"

// The native engines write the response themselves (HTTP/1.1 and HTTP/2 each
// have their own writer, and the adaptive engine switches between epoll and
// io_uring): one Content-Length and one Content-Type on each of them. The std
// engine's cell is in adapt_wire_test.go.
func TestAdaptContentLengthAndTypeOnTheNativeEngines(t *testing.T) {
	for _, e := range engines761 {
		if e.name == "std" {
			continue
		}
		t.Run(e.name, func(t *testing.T) {
			addr := startServer421(t, e.eng, adaptWireRoutes)
			t.Run("h1", func(t *testing.T) { checkAdaptWireH1(t, addr) })
			t.Run("h2", func(t *testing.T) { checkAdaptWireH2(t, addr) })
		})
	}
}
