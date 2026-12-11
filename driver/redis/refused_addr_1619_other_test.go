//go:build !linux

package redis

import (
	"net"
	"testing"
)

// refusedAddr1619 returns the address of a port that was listened on and
// closed. Here the port is not held, so another server can take it between the
// close and the dial; the Linux variant, which CI runs, holds it.
func refusedAddr1619(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}
