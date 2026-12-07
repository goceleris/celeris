//go:build linux

package celeris_test

import "testing"

// The native engines write the response headers themselves (HTTP/1.1 and
// HTTP/2 each have their own writer, and the adaptive engine switches between
// epoll and io_uring): AddHeader twice and then SetHeader or SetHeaderTrust
// leaves one value on the wire on each of them. The std engine's cell is in
// set_header_one_value_test.go.
func TestSetHeaderLeavesOneValueOnTheNativeEngines(t *testing.T) {
	for _, e := range engines761 {
		if e.name == "std" {
			continue
		}
		t.Run(e.name, func(t *testing.T) {
			addr := startServer421(t, e.eng, setHeaderRoutes)
			t.Run("h1", func(t *testing.T) { checkSetHeaderH1(t, addr) })
			t.Run("h2", func(t *testing.T) { checkSetHeaderH2(t, addr) })
		})
	}
}
