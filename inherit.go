package celeris

import (
	"net"
	"sync"
)

// inherited is the set of listeners InheritListener returned that no server
// has started on yet (celeris#1589). A server started on one of them through
// StartWithListener treats its address as shared on purpose for that start,
// as with Config.ReusePort, because the process that handed the socket over
// still listens on it. The set is keyed by the listener value itself (the
// identity of the *net.TCPListener), never by descriptor number: a number is
// reused as soon as its socket closes, and a stale entry would wave another
// listener through. An entry is removed when a start takes it; one whose
// listener is never started costs a few bytes.
var inherited struct {
	mu  sync.Mutex
	set map[net.Listener]struct{}
}

func recordInherited(ln net.Listener) {
	inherited.mu.Lock()
	defer inherited.mu.Unlock()
	if inherited.set == nil {
		inherited.set = make(map[net.Listener]struct{})
	}
	inherited.set[ln] = struct{}{}
}

// takeInherited reports whether ln came from InheritListener and has not been
// started on yet, and removes it from the set.
func takeInherited(ln net.Listener) bool {
	inherited.mu.Lock()
	defer inherited.mu.Unlock()
	if _, ok := inherited.set[ln]; !ok {
		return false
	}
	delete(inherited.set, ln)
	return true
}

// sharedByHandOff reports whether a start on ln may skip the address check:
// ln came from InheritListener and no start has used it, AND its descriptor
// is a listening socket (SO_ACCEPTCONN) bound to exactly ln's address, the
// address the engine will bind (inheritedListening). The record alone is not
// enough: it says where the listener came from, the kernel says what it is
// now. The entry is used up either way.
func sharedByHandOff(ln net.Listener) bool {
	return ln != nil && takeInherited(ln) && inheritedListening(ln)
}
