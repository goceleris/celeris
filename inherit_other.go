//go:build !linux

package celeris

import "net"

// inheritedListening: the address check runs on the native engines only,
// which are Linux-only, so there is nothing to pass elsewhere.
func inheritedListening(net.Listener) bool { return false }
