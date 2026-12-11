//go:build linux

package celeris

import (
	"net"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

// celeris#1589: a listener InheritListener returned is a hand-off, and a start
// on it shares the address without Config.ReusePort, once, and only while its
// descriptor is a listening socket on exactly that address. Every case runs
// beside an old server A that still listens on the address (a native server,
// whose SO_REUSEPORT listeners the new server's loops can bind beside).

// inheritFrom1589 hands ln's socket to InheritListener as a child process
// would get it: a descriptor number in the environment. ln itself stays the
// test's (closed at the end).
func inheritFrom1589(t *testing.T, ln net.Listener) net.Listener {
	t.Helper()
	rc, err := ln.(syscall.Conn).SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	var dup int
	var derr error
	if err := rc.Control(func(fd uintptr) { dup, derr = unix.Dup(int(fd)) }); err != nil || derr != nil {
		t.Fatalf("dup: %v %v", err, derr)
	}
	t.Setenv("CELERIS_TEST_LISTENER_FD", strconv.Itoa(dup))
	got, err := InheritListener("CELERIS_TEST_LISTENER_FD")
	if err != nil || got == nil {
		t.Fatalf("InheritListener: %v, %v", got, err)
	}
	if _, ok := got.(*net.TCPListener); !ok {
		t.Fatalf("InheritListener returned %T, want *net.TCPListener", got)
	}
	return got
}

// oldPair1589 starts A (engine e, ReusePort so that the socket below can join
// it) on a fresh 127.0.0.1 port, and makes the socket an old process would
// hand over: a listener with SO_REUSEPORT on the same address.
func oldPair1589(t *testing.T, e EngineType) (addr string, handed net.Listener) {
	t.Helper()
	addr = "127.0.0.1:" + strconv.Itoa(port1589(t))
	mustStart1589(t, e, "old", Config{Addr: addr, ReusePort: true}, nil)
	ln, err := reuseListen1589(addr)
	if err != nil {
		t.Fatalf("the old process's listener: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return addr, ln
}

func TestInheritedListenerSharesTheAddress1589(t *testing.T) {
	for _, e := range nativeEngines1589 {
		t.Run(e.String(), func(t *testing.T) {
			requireEngine1589(t, e)

			t.Run("inherited-passes-once", func(t *testing.T) {
				addr, handed := oldPair1589(t, e)
				ln := inheritFrom1589(t, handed)
				_ = handed.Close() // the old process's copy goes; the inherited one listens
				mustStart1589(t, e, "new", Config{}, ln)
				got := names1589(t, addr, 64)
				t.Logf("celeris1589 inherited: engine=%v answers=%v", e, got)
				if got["old"] == 0 || got["new"] == 0 {
					t.Errorf("answers %v: both should serve", got)
				}
				// The same listener value again: its entry was used.
				rb, err := start1589(t, e, "again", Config{}, ln)
				if rb != nil {
					rb.stop(t)
				}
				checkRefused1589(t, e, addr, err)
			})

			// A listener the process made itself (not from InheritListener) while
			// the old server holds the address. A plain net.Listen cannot even be
			// made beside the old server's SO_REUSEPORT listeners; this one sets
			// SO_REUSEPORT so that the start is what is judged.
			t.Run("own-listener-is-refused", func(t *testing.T) {
				addr, handed := oldPair1589(t, e)
				rb, err := start1589(t, e, "new", Config{}, handed)
				if rb != nil {
					rb.stop(t)
				}
				checkRefused1589(t, e, addr, err)
			})

			t.Run("not-listening-is-refused", func(t *testing.T) {
				addr, handed := oldPair1589(t, e)
				ln := inheritFrom1589(t, handed)
				_ = handed.Close()
				// shutdown(2) takes a Linux listener out of LISTEN: SO_ACCEPTCONN is 0.
				rc, _ := ln.(syscall.Conn).SyscallConn()
				_ = rc.Control(func(fd uintptr) { _ = unix.Shutdown(int(fd), unix.SHUT_RD) })
				rb, err := start1589(t, e, "new", Config{}, ln)
				if rb != nil {
					rb.stop(t)
				}
				checkRefused1589(t, e, addr, err)
			})

			// A listening socket on another port inside a wrapper whose Addr()
			// names the old server's address: not what InheritListener returns,
			// so never in the record. The native engines refuse the wrapper by
			// its type, before they look at the address (celeris#1682).
			t.Run("another-address-is-refused", func(t *testing.T) {
				addr, _ := oldPair1589(t, e)
				other, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = other.Close() })
				ta, _ := net.ResolveTCPAddr("tcp", addr)
				lying := &addrLie1589{TCPListener: other.(*net.TCPListener), addr: ta}
				recordInherited(lying)
				if sharedByHandOff(lying) {
					t.Fatal("a wrapper bound elsewhere passed as a hand-off on " + addr)
				}
				rb, err := start1589(t, e, "new", Config{}, lying)
				if rb != nil {
					rb.stop(t)
				}
				if err == nil || !strings.Contains(err.Error(), "listener of type *celeris.addrLie1589") {
					t.Fatalf("%v started on a wrapper, or refused it for another reason: %v", e, err)
				}
			})
		})
	}
}

type addrLie1589 struct {
	*net.TCPListener
	addr *net.TCPAddr
}

func (l *addrLie1589) Addr() net.Addr { return l.addr }

// TestInheritedEntryIsKeyedByIdentity1589: the record is the listener value;
// a different listener on the same descriptor number, or a second take, is
// not in it.
func TestInheritedEntryIsKeyedByIdentity1589(t *testing.T) {
	a, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = a.Close() }()
	b, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Close() }()
	recordInherited(a)
	if takeInherited(b) {
		t.Error("a listener that was not recorded was taken")
	}
	if !takeInherited(a) {
		t.Error("the recorded listener was not taken")
	}
	if takeInherited(a) {
		t.Error("the recorded listener was taken twice")
	}
}
