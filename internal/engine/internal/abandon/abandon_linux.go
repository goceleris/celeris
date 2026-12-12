//go:build linux

// Package abandon shuts down the sockets of an engine that has run out of
// shutdown time with handlers still running, from a goroutine that is not the
// engine's own.
//
// A handler cannot be stopped, and the loop or worker that runs it (or waits
// for it) cannot do anything else until it returns, so the sockets it holds
// are reached from outside. Two rules keep that safe:
//
//   - A socket is shut down with shutdown(2), never closed. The descriptor
//     number stays allocated to the engine until the engine closes it itself,
//     so a write the still-running handler makes later is refused or
//     discarded (the read side sees end of file) and can never reach a socket
//     that was given the same number afterwards.
//   - The number is not trusted. A descriptor the engine may close while this
//     package looks at it is first duplicated: the duplicate names the socket
//     as it was at that instant, whatever the engine does with its own
//     number, and every later step uses the duplicate. Where the number came
//     from a listing that can be stale (an epoll set's), the duplicate's inode
//     must be the listed one.
package abandon

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

// Counts is what a pass shut down.
type Counts struct {
	Listeners int
	Conns     int
}

// Add returns c plus o.
func (c Counts) Add(o Counts) Counts {
	return Counts{c.Listeners + o.Listeners, c.Conns + o.Conns}
}

// Shutdown shuts down the socket behind descriptor fd if it is a TCP socket
// bound to local port port: for reading if it listens (which takes it out of
// the SO_REUSEPORT group and frees the address at once, whatever file
// references remain, such as an armed io_uring accept), for reading and
// writing otherwise. wantIno, when not zero, is the inode the caller expects
// fd to name; a different one means the number was reused and nothing is done.
//
// The caller must know that fd cannot be closed and reissued between its
// decision to call and this call's duplication of it, or pass wantIno.
func Shutdown(fd int, wantIno uint64, port int) Counts {
	nfd, err := Dup(fd)
	if err != nil {
		return Counts{}
	}
	return ShutdownDup(nfd, wantIno, port)
}

// Dup duplicates descriptor fd. A caller that can show fd open and its own for
// the instant of the call (under the lock the engine takes to close it) takes
// the duplicate there and hands it to ShutdownDup later, outside the lock.
func Dup(fd int) (int, error) {
	return unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, 0)
}

// ShutdownDup is Shutdown for a duplicate made by Dup; it closes nfd.
func ShutdownDup(nfd int, wantIno uint64, port int) Counts {
	return shutdownDup(nfd, wantIno, port, kindAny)
}

// What a pass shuts down: every socket, the listeners alone, or everything but
// the listeners.
const (
	kindAny = iota
	kindListeners
	kindConns
)

func shutdownDup(nfd int, wantIno uint64, port int, kind int) Counts {
	defer func() { _ = unix.Close(nfd) }()
	var st unix.Stat_t
	if err := unix.Fstat(nfd, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFSOCK {
		return Counts{}
	}
	if wantIno != 0 && st.Ino != wantIno {
		return Counts{}
	}
	sa, err := unix.Getsockname(nfd)
	if err != nil {
		return Counts{}
	}
	var p int
	switch a := sa.(type) {
	case *unix.SockaddrInet4:
		p = a.Port
	case *unix.SockaddrInet6:
		p = a.Port
	default:
		return Counts{}
	}
	if p != port {
		return Counts{}
	}
	if typ, err := unix.GetsockoptInt(nfd, unix.SOL_SOCKET, unix.SO_TYPE); err != nil || typ != unix.SOCK_STREAM {
		return Counts{}
	}
	if acc, err := unix.GetsockoptInt(nfd, unix.SOL_SOCKET, unix.SO_ACCEPTCONN); err == nil && acc == 1 {
		if kind == kindConns {
			return Counts{}
		}
		if unix.Shutdown(nfd, unix.SHUT_RD) == nil {
			return Counts{Listeners: 1}
		}
		return Counts{}
	}
	if kind == kindListeners {
		return Counts{}
	}
	if unix.Shutdown(nfd, unix.SHUT_RDWR) == nil {
		return Counts{Conns: 1}
	}
	return Counts{}
}

// ShutdownByInode shuts down, as Shutdown does, every descriptor of this
// process that names a socket whose inode is in inodes, found through
// /proc/self/fd. It is how an owner that recorded its listener's inode, and
// not its descriptor number (which the owner closes and the process reissues
// on its own schedule), reaches the listener. A socket already closed is not
// listed and nothing is done for it. ok is false where /proc/self/fd cannot be
// read.
func ShutdownByInode(inodes map[uint64]struct{}, port int) (c Counts, ok bool) {
	if len(inodes) == 0 {
		return Counts{}, true
	}
	d, err := os.Open("/proc/self/fd")
	if err != nil {
		return Counts{}, false
	}
	names, err := d.Readdirnames(-1)
	_ = d.Close()
	if err != nil {
		return Counts{}, false
	}
	for _, name := range names {
		fd, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		target, err := os.Readlink("/proc/self/fd/" + name)
		if err != nil || !strings.HasPrefix(target, "socket:[") {
			continue
		}
		ino, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]"), 10, 64)
		if err != nil {
			continue
		}
		if _, want := inodes[ino]; want {
			c = c.Add(Shutdown(fd, ino, port))
		}
	}
	return c, true
}

// AfterEpollSetRead is a test seam (celeris#1573): ShutdownEpollSet calls it
// after it has read the epoll set and before it shuts any entry down, so a test
// can make a connection arrive after the read. nil outside tests; read only
// here, on the abandon's own goroutine, never on a serving path.
var AfterEpollSetRead atomic.Pointer[func()]

// FdinfoUnreadableForTest makes ShutdownEpollSet behave as on a host where
// /proc/self/fdinfo cannot be read (celeris#1573): nothing is shut down and ok
// is false. Tests only; one atomic load per call, on the shutdown path.
var FdinfoUnreadableForTest atomic.Bool

// ShutdownEpollSet shuts down every TCP socket bound to local port port that
// is registered in the epoll instance epfd, as Shutdown does, the listeners
// first and the connections after them (celeris#1573). The caller holds
// epfd open for the call (it duplicates it here, so a close afterwards is
// harmless). The set is read from /proc/self/fdinfo; where that cannot be read
// nothing is done and ok is false.
func ShutdownEpollSet(epfd, port int) (c Counts, ok bool) {
	if FdinfoUnreadableForTest.Load() {
		return Counts{}, false // a test of a host where /proc cannot be read
	}
	nfd, err := unix.FcntlInt(uintptr(epfd), unix.F_DUPFD_CLOEXEC, 0)
	if err != nil {
		return Counts{}, false
	}
	defer func() { _ = unix.Close(nfd) }()
	f, err := os.Open("/proc/self/fdinfo/" + strconv.Itoa(nfd))
	if err != nil {
		return Counts{}, false
	}
	defer func() { _ = f.Close() }()
	type entry struct {
		fd  int
		ino uint64
	}
	var entries []entry
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fd, ino, found := parseTfdLine(sc.Text())
		if found {
			entries = append(entries, entry{fd, ino})
		}
	}
	if sc.Err() != nil {
		return Counts{}, false
	}
	if h := AfterEpollSetRead.Load(); h != nil {
		(*h)()
	}
	// Listeners first, so that no connection is queued on, or accepted from, a
	// listener of the set while the connections are being shut down: that walk
	// takes time proportional to the connections, and the listener stayed open
	// for all of it when the entries were taken in the order the kernel lists
	// them. The order does not change when the port is free (a listener's
	// shutdown frees the address at once, whatever else is still open); it only
	// moves the listener's shutdown to the start of the pass. A second pass
	// takes the rest; an entry that is not a listener costs the first pass one
	// duplicate and the checks up to its SO_ACCEPTCONN read, nothing more.
	// A listener shut down in the first pass no longer reports SO_ACCEPTCONN,
	// so it is marked and skipped in the second.
	listener := make([]bool, len(entries))
	for i, e := range entries {
		if nfd, err := Dup(e.fd); err == nil {
			lc := shutdownDup(nfd, e.ino, port, kindListeners)
			listener[i] = lc.Listeners > 0
			c = c.Add(lc)
		}
	}
	for i, e := range entries {
		if listener[i] {
			continue
		}
		if nfd, err := Dup(e.fd); err == nil {
			c = c.Add(shutdownDup(nfd, e.ino, port, kindConns))
		}
	}
	return c, true
}

// parseTfdLine reads one registration line of an epoll descriptor's fdinfo:
//
//	tfd:        7 events:       19 data:                7  pos:0 ino:20c9d sdev:9
//
// It returns the registered descriptor and the inode of its file. A line
// without both is not a registration.
func parseTfdLine(line string) (fd int, ino uint64, ok bool) {
	if !strings.HasPrefix(line, "tfd:") {
		return 0, 0, false
	}
	fields := strings.Fields(line)
	haveFD, haveIno := false, false
	for i, f := range fields {
		switch {
		case f == "tfd:" && i+1 < len(fields):
			v, err := strconv.Atoi(fields[i+1])
			if err != nil {
				return 0, 0, false
			}
			fd, haveFD = v, true
		case strings.HasPrefix(f, "ino:"):
			v, err := strconv.ParseUint(strings.TrimPrefix(f, "ino:"), 16, 64)
			if err != nil {
				return 0, 0, false
			}
			ino, haveIno = v, true
		}
	}
	return fd, ino, haveFD && haveIno && ino != 0
}

// String is for logs.
func (c Counts) String() string {
	return fmt.Sprintf("%d listeners, %d connections", c.Listeners, c.Conns)
}
