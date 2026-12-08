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

// inodeListens reports whether /proc/net/tcp or /proc/net/tcp6 lists a LISTEN
// socket on port with that inode.
func inodeListens(inode uint64, port int) bool {
	want := strconv.FormatUint(inode, 10)
	for _, file := range procNetFiles() {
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

// HandedAlone reports whether ln's own bind proved that no other socket
// listened on an address the engine's sockets will bind: ln is a listening
// socket bound to the address it reports, without SO_REUSEPORT, bound to no
// device, and, when it is IPv6, with
// the IPV6_V6ONLY a new socket of this host gets (which the engines' sockets
// keep). The epoll and io_uring engines read it before they close a listener
// handed to StartWithListener (celeris#1654): a refusal after that close by a
// socket that is not ln's is then one that took the port in the moment it was
// free (TakenInGap). A listener for which it is false may have had another
// listener beside it all along, and its refusal keeps the probe's wording.
func HandedAlone(ln net.Listener) bool {
	want, ok := ln.Addr().(*net.TCPAddr)
	if !ok || want == nil {
		return false
	}
	sc, ok := ln.(syscall.Conn)
	if !ok {
		return false
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return false
	}
	alone := false
	_ = rc.Control(func(fd uintptr) {
		if v, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_ACCEPTCONN); err != nil || v != 1 {
			return
		}
		if v, err := unix.GetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT); err != nil || v != 0 {
			return
		}
		if dev, err := unix.GetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE); err == nil && dev != "" {
			return
		}
		sa, err := unix.Getsockname(int(fd))
		if err != nil {
			return
		}
		// Bound where it says it is: a wrapper whose Addr names another
		// address proves nothing about that address.
		switch b := sa.(type) {
		case *unix.SockaddrInet4:
			if b.Port != want.Port || !net.IP(b.Addr[:]).Equal(want.IP) {
				return
			}
		case *unix.SockaddrInet6:
			if b.Port != want.Port || !net.IP(b.Addr[:]).Equal(want.IP) {
				return
			}
		default:
			return
		}
		if _, v6 := sa.(*unix.SockaddrInet6); v6 {
			v, err := unix.GetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_V6ONLY)
			if err != nil || v != hostV6Only() {
				return
			}
		}
		alone = true
	})
	return alone
}

// hostV6Only is the IPV6_V6ONLY a new IPv6 socket gets on this host
// (net.ipv6.bindv6only), or -1 when it cannot be read.
func hostV6Only() int {
	fd, err := unix.Socket(unix.AF_INET6, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1
	}
	defer func() { _ = unix.Close(fd) }()
	v, err := unix.GetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY)
	if err != nil {
		return -1
	}
	return v
}

// procNetDir is where HandedOver reads the kernel's TCP tables; a test points
// it at a directory that does not exist to model a /proc that cannot be read
// (SetProcNetDirForTest).
var procNetDir atomic.Pointer[string]

func procNetFiles() []string {
	dir := "/proc/net"
	if d := procNetDir.Load(); d != nil {
		dir = *d
	}
	return []string{dir + "/tcp", dir + "/tcp6"}
}

// ProcNetReadable reports whether HandedOver can read the kernel's TCP table
// of addr's family. When it cannot (a sandbox, a hardened /proc), HandedOver
// sees no copy of a handed socket and says nothing, so a refusal cannot be
// put down to the moment between the close and the bind (TakenInGap): the
// engines keep the probe's wording then (celeris#1654).
func ProcNetReadable(addr string, parse func(string) (unix.Sockaddr, error)) bool {
	files := procNetFiles()
	file := files[0]
	if sa, err := parse(addr); err == nil {
		if _, v6 := sa.(*unix.SockaddrInet6); v6 {
			file = files[1]
		}
	}
	f, err := os.Open(file)
	if err != nil {
		return false
	}
	_ = f.Close()
	return true
}

// SetProcNetDirForTest points HandedOver and ProcNetReadable at dir instead of
// /proc/net and returns the func that puts /proc/net back. Not for use outside
// tests.
func SetProcNetDirForTest(dir string) (restore func()) {
	prev := procNetDir.Swap(&dir)
	return func() { procNetDir.Store(prev) }
}
