//go:build linux

package abandon

import (
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestParseTfdLine(t *testing.T) {
	for _, tc := range []struct {
		line string
		fd   int
		ino  uint64
		ok   bool
	}{
		{"tfd:        7 events:       19 data:                7  pos:0 ino:20c9d sdev:9", 7, 0x20c9d, true},
		{"tfd:       12 events:       19 data:   7ffff7ffffff0000  pos:0 ino:6e8f sdev:9", 12, 0x6e8f, true},
		{"pos:\t0", 0, 0, false},
		{"flags:\t02000002", 0, 0, false},
		{"tfd:        7 events:       19 data:                7  pos:0 sdev:9", 0, 0, false},
		{"tfd:        x events:       19 data:                7  pos:0 ino:1 sdev:9", 0, 0, false},
	} {
		fd, ino, ok := parseTfdLine(tc.line)
		if ok != tc.ok || (ok && (fd != tc.fd || ino != tc.ino)) {
			t.Errorf("parseTfdLine(%q) = %d, %#x, %v; want %d, %#x, %v", tc.line, fd, ino, ok, tc.fd, tc.ino, tc.ok)
		}
	}
}

func listenerFD(t *testing.T, ln *net.TCPListener) int {
	t.Helper()
	rc, err := ln.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	fd := -1
	if err := rc.Control(func(u uintptr) { fd = int(u) }); err != nil {
		t.Fatal(err)
	}
	return fd
}

func connFD(t *testing.T, c *net.TCPConn) int {
	t.Helper()
	rc, err := c.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	fd := -1
	if err := rc.Control(func(u uintptr) { fd = int(u) }); err != nil {
		t.Fatal(err)
	}
	return fd
}

func inodeOf(t *testing.T, fd int) uint64 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		t.Fatal(err)
	}
	return st.Ino
}

// rig is a listener with one accepted connection and its client.
type rig struct {
	ln       *net.TCPListener
	server   *net.TCPConn
	client   *net.TCPConn
	port     int
	lnFD     int
	serverFD int
}

func newRig(t *testing.T) *rig {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ln := l.(*net.TCPListener)
	t.Cleanup(func() { _ = ln.Close() })
	port := ln.Addr().(*net.TCPAddr).Port
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	s, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	r := &rig{ln: ln, server: s.(*net.TCPConn), client: c.(*net.TCPConn), port: port}
	r.lnFD = listenerFD(t, ln)
	r.serverFD = connFD(t, r.server)
	return r
}

func TestShutdownListenerFreesTheAddress(t *testing.T) {
	r := newRig(t)
	if got := Shutdown(r.lnFD, 0, r.port); got != (Counts{Listeners: 1}) {
		t.Fatalf("Shutdown(listener) = %+v, want one listener", got)
	}
	// The listener is shut down, not closed: the number is still the
	// process's, and a plain bind (no SO_REUSEPORT) of the address succeeds.
	if _, err := unix.FcntlInt(uintptr(r.lnFD), unix.F_GETFD, 0); err != nil {
		t.Errorf("the listener's descriptor was closed: %v", err)
	}
	l2, err := net.Listen("tcp", r.ln.Addr().String())
	if err != nil {
		t.Fatalf("the address is not free after the shutdown of the listener: %v", err)
	}
	_ = l2.Close()
}

func TestShutdownConnEndsTheStream(t *testing.T) {
	r := newRig(t)
	if got := Shutdown(r.serverFD, 0, r.port); got != (Counts{Conns: 1}) {
		t.Fatalf("Shutdown(conn) = %+v, want one connection", got)
	}
	_ = r.client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := r.client.Read(make([]byte, 8)); err != io.EOF {
		t.Errorf("the peer read %v, want EOF", err)
	}
	// A write on the shut-down connection fails, and the number stays open.
	if _, err := unix.Write(r.serverFD, []byte("late")); err == nil {
		t.Error("a write on the shut-down connection succeeded")
	}
	if _, err := unix.FcntlInt(uintptr(r.serverFD), unix.F_GETFD, 0); err != nil {
		t.Errorf("the connection's descriptor was closed: %v", err)
	}
}

func TestShutdownSkipsOtherPortsAndWrongInodes(t *testing.T) {
	r := newRig(t)
	// The client's end is bound to an ephemeral port, not the server's.
	if got := Shutdown(connFD(t, r.client), 0, r.port); got != (Counts{}) {
		t.Errorf("Shutdown(client end) = %+v, want nothing: not the server's port", got)
	}
	// An inode that is not the descriptor's: the number was reused.
	if got := Shutdown(r.serverFD, inodeOf(t, r.serverFD)+1, r.port); got != (Counts{}) {
		t.Errorf("Shutdown with a wrong inode = %+v, want nothing", got)
	}
	// The right inode.
	if got := Shutdown(r.serverFD, inodeOf(t, r.serverFD), r.port); got != (Counts{Conns: 1}) {
		t.Errorf("Shutdown with the right inode = %+v, want one connection", got)
	}
	// Not a socket.
	pr, pw, err := osPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(pr) }()
	defer func() { _ = unix.Close(pw) }()
	if got := Shutdown(pr, 0, r.port); got != (Counts{}) {
		t.Errorf("Shutdown(pipe) = %+v, want nothing", got)
	}
	// Not open.
	if got := Shutdown(1<<20, 0, r.port); got != (Counts{}) {
		t.Errorf("Shutdown(closed number) = %+v, want nothing", got)
	}
}

func osPipe() (r, w int, err error) {
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		return -1, -1, err
	}
	return p[0], p[1], nil
}

func TestShutdownEpollSetReachesOnlyTheServersSockets(t *testing.T) {
	r := newRig(t)
	epfd, err := unix.EpollCreate1(unix.EPOLL_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(epfd) }()
	for _, fd := range []int{r.lnFD, r.serverFD, connFD(t, r.client)} {
		if err := unix.EpollCtl(epfd, unix.EPOLL_CTL_ADD, fd, &unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(fd)}); err != nil {
			t.Fatal(err)
		}
	}
	efd, err := unix.Eventfd(0, unix.EFD_CLOEXEC)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(efd) }()
	if err := unix.EpollCtl(epfd, unix.EPOLL_CTL_ADD, efd, &unix.EpollEvent{Events: unix.EPOLLIN, Fd: int32(efd)}); err != nil {
		t.Fatal(err)
	}
	c, ok := ShutdownEpollSet(epfd, r.port)
	if !ok {
		t.Skip("/proc/self/fdinfo is not readable here")
	}
	if c != (Counts{Listeners: 1, Conns: 1}) {
		t.Errorf("ShutdownEpollSet = %+v, want the listener and the accepted connection (not the client's end, not the eventfd)", c)
	}
	_ = r.client.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := r.client.Read(make([]byte, 8)); err != io.EOF {
		t.Errorf("the peer read %v, want EOF", err)
	}
}

func TestShutdownByInode(t *testing.T) {
	r := newRig(t)
	c, ok := ShutdownByInode(map[uint64]struct{}{inodeOf(t, r.lnFD): {}}, r.port)
	if !ok {
		t.Skip("/proc/self/fd is not readable here")
	}
	if c != (Counts{Listeners: 1}) {
		t.Errorf("ShutdownByInode = %+v, want the listener alone", c)
	}
	l2, err := net.Listen("tcp", r.ln.Addr().String())
	if err != nil {
		t.Fatalf("the address is not free: %v", err)
	}
	_ = l2.Close()
	// An inode nothing has open finds nothing.
	if c, _ := ShutdownByInode(map[uint64]struct{}{1: {}}, r.port); c != (Counts{}) {
		t.Errorf("ShutdownByInode(unused inode) = %+v", c)
	}
}
