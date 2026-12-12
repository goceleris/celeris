//go:build linux

package celeris_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris"
)

// TestStartWithListenerReadsNoProcNet1654: StartWithListener on the epoll and
// io_uring engines closes the listener it is given and binds sockets of its
// own; in between, the port has no listener and another socket can take it. A
// read of /proc/net/tcp in that moment makes it several times longer, so a
// start that succeeds without Config.ReusePort must not read the table
// (celeris#1654).
//
// The test sees the read from outside the server, with no hook in it: the
// kernel reports every open of this process's /proc/net/tcp and tcp6 to an
// inotify watch. Nothing is timed. With ReusePort set the server does read the
// table in that moment, so that start shows that the watch sees the server's
// own read.
func TestStartWithListenerReadsNoProcNet1654(t *testing.T) {
	sawOpen := watchProcNet1654(t)
	if _, err := os.ReadFile("/proc/net/tcp"); err != nil {
		t.Fatal(err)
	}
	if !sawOpen() {
		t.Fatal("the watch did not report this test's own open of /proc/net/tcp")
	}
	for _, e := range []struct {
		name   string
		engine celeris.EngineType
	}{{"epoll", celeris.Epoll}, {"io_uring", celeris.IOUring}} {
		t.Run(e.name, func(t *testing.T) {
			if !startHanded1654(t, e.engine, true, sawOpen) {
				t.Fatal("ReusePort set: the watch saw no open of /proc/net/tcp by the start, " +
					"so it cannot judge the start without ReusePort")
			}
			// Anything else in this process that opened the table during a start
			// would be seen too, so one clean start in three passes. A server
			// that reads it on the way to binding does so at every start.
			for range 3 {
				if !startHanded1654(t, e.engine, false, sawOpen) {
					return
				}
			}
			t.Error("three starts out of three opened /proc/net/tcp or tcp6 before the server was bound; " +
				"a start that succeeds without ReusePort must not read them, " +
				"the read lengthens the moment in which the port has no listener")
		})
	}
}

// watchProcNet1654 watches this process's /proc/net. The func it returns
// reports whether tcp or tcp6 there was opened since its last call. The kernel
// queues the event inside the open, so none is still on its way.
func watchProcNet1654(t *testing.T) func() bool {
	t.Helper()
	// Held open for the whole test, so the watched directory stays the one a
	// later open of /proc/net/tcp goes through.
	dir, err := os.Open("/proc/self/net")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = dir.Close() })
	fd, err := unix.InotifyInit1(unix.IN_NONBLOCK | unix.IN_CLOEXEC)
	if err != nil {
		t.Fatalf("inotify_init1: %v", err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	if _, err := unix.InotifyAddWatch(fd, "/proc/self/net", unix.IN_OPEN); err != nil {
		t.Fatalf("inotify_add_watch /proc/self/net: %v", err)
	}
	buf := make([]byte, 64<<10)
	return func() bool {
		saw := false
		for {
			n, err := unix.Read(fd, buf)
			if errors.Is(err, unix.EINTR) {
				continue
			}
			if errors.Is(err, unix.EAGAIN) {
				return saw
			}
			if err != nil {
				t.Fatalf("read of the inotify descriptor: %v", err)
			}
			// struct inotify_event: wd, mask, cookie, len (4 bytes each),
			// then len bytes of NUL-padded name.
			for off := 0; off+unix.SizeofInotifyEvent <= n; {
				end := off + unix.SizeofInotifyEvent + int(binary.NativeEndian.Uint32(buf[off+12:]))
				switch string(bytes.TrimRight(buf[off+unix.SizeofInotifyEvent:end], "\x00")) {
				case "tcp", "tcp6":
					saw = true
				}
				off = end
			}
		}
	}
}

// startHanded1654 starts a server on a listener of its own through
// StartWithListener, stops it, and reports whether /proc/net/tcp or tcp6 was
// opened between the call and the server being bound. A start that loses the
// port to another socket, or that the memlock limit refuses for the moment, is
// made again.
func startHanded1654(t *testing.T, engine celeris.EngineType, reusePort bool, sawOpen func() bool) bool {
	t.Helper()
	for attempt := 1; ; attempt++ {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		s := celeris.New(celeris.Config{Engine: engine, Workers: 2, ReusePort: reusePort, ShutdownTimeout: 5 * time.Second})
		ctx, cancel := context.WithCancel(context.Background())
		sawOpen() // forget what came before this start
		done := make(chan error, 1)
		go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
		deadline := time.Now().Add(20 * time.Second)
		for err = nil; s.Addr() == nil && err == nil; time.Sleep(time.Millisecond) {
			select {
			case err = <-done:
				if err == nil {
					err = errors.New("the start returned nil before the server was bound")
				}
			default:
				if time.Now().After(deadline) {
					cancel()
					t.Fatal("the server did not bind in 20 s")
				}
			}
		}
		if err == nil {
			saw := sawOpen()
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("server: %v", err)
			}
			return saw
		}
		cancel()
		_ = ln.Close()
		if attempt < 10 && (errors.Is(err, celeris.ErrAddrInUse) || errors.Is(err, syscall.ENOMEM)) {
			time.Sleep(200 * time.Millisecond)
			continue
		}
		if engine == celeris.IOUring && os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") != "1" {
			t.Skipf("io_uring does not start here: %v", err)
		}
		t.Fatalf("start: %v", err)
	}
}
