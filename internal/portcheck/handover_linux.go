//go:build linux

package portcheck

import (
	"bufio"
	"net"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"
)

// ListenerInode returns the inode of ln's socket (the number /proc/net/tcp
// lists it by), or 0 when ln has no descriptor to ask. The epoll and io_uring
// engines read it before they close a listener handed to StartWithListener.
func ListenerInode(ln net.Listener) uint64 {
	sc, ok := ln.(syscall.Conn)
	if !ok {
		return 0
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return 0
	}
	var ino uint64
	_ = rc.Control(func(fd uintptr) {
		var st unix.Stat_t
		if unix.Fstat(int(fd), &st) == nil {
			ino = st.Ino
		}
	})
	return ino
}

// HandedOver is the check of a listener handed to StartWithListener, run by
// the epoll and io_uring engines after they closed it, whatever ReusePort
// says: when the same socket (inode) still listens on the port, its
// descriptor is open in another process (the old process of a descriptor
// hand-off kept it), and the engines' own sockets cannot bind beside a
// listener that is not theirs. It returns the *InUseError (Share HandedOver)
// that says so and names the way that works, or nil.
func HandedOver(addr string, parse func(string) (unix.Sockaddr, error), inode uint64) error {
	if inode == 0 {
		return nil
	}
	sa, err := parse(addr)
	if err != nil {
		return nil
	}
	port := sockaddrPort(sa)
	if port == 0 || !inodeListens(inode, port) {
		return nil
	}
	return &InUseError{Addr: addr, Err: unix.EADDRINUSE, Share: ShareHandedOver}
}

// handedOverReads counts the reads of /proc/net/tcp and tcp6 that
// inodeListens makes, for the test of celeris#1654 (d): a start that is not
// refused makes none.
var handedOverReads atomic.Int64

// HandedOverReads returns how many times HandedOver has read /proc. For tests.
func HandedOverReads() int64 { return handedOverReads.Load() }

// inodeListens reports whether /proc/net/tcp or /proc/net/tcp6 lists a LISTEN
// socket on port with that inode.
func inodeListens(inode uint64, port int) bool {
	handedOverReads.Add(1)
	want := strconv.FormatUint(inode, 10)
	for _, file := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		f, err := os.Open(file)
		if err != nil {
			continue
		}
		s := bufio.NewScanner(f)
		s.Buffer(make([]byte, 0, 64<<10), 256<<10)
		found := false
		for s.Scan() {
			fields := strings.Fields(s.Text())
			// fields[1] = local address:port (hex), [3] = state (0A = LISTEN), [9] = inode.
			if len(fields) < 10 || fields[3] != "0A" || fields[9] != want {
				continue
			}
			if i := strings.LastIndexByte(fields[1], ':'); i >= 0 {
				if p, err := strconv.ParseInt(fields[1][i+1:], 16, 32); err == nil && int(p) == port {
					found = true
					break
				}
			}
		}
		_ = f.Close()
		if found {
			return true
		}
	}
	return false
}

// AcceptQueueLen returns the number of connections in the accept queue of the
// listening socket fd: for a socket in LISTEN, TCP_INFO's tcpi_unacked is the
// queue's current length (sk_ack_backlog, what ss shows as Recv-Q). A
// connection TCP_DEFER_ACCEPT still holds back is not in it. The engines read
// it when a graceful shutdown takes their listeners out of the port
// (celeris#1589): it bounds the drain to one pass of what is queued then.
// It returns 0 when it cannot be read.
func AcceptQueueLen(fd int) int {
	if fd < 0 {
		return 0
	}
	info, err := unix.GetsockoptTCPInfo(fd, unix.IPPROTO_TCP, unix.TCP_INFO)
	if err != nil || info.State != unix.BPF_TCP_LISTEN {
		return 0
	}
	return int(info.Unacked)
}
