//go:build linux

package celeris

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// celeris#1589: the adaptive engine checks the address in New, before it
// takes its port hold, and returns the refusal from Listen, before the start
// engine binds. These tests pin what that leaves behind and when it happens.

// fdKinds1589 counts this process's open descriptors by kind (/proc/self/fd):
// sockets, epoll descriptors, io_uring rings, eventfds, and everything.
func fdKinds1589(t *testing.T) map[string]int {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Fatalf("read /proc/self/fd: %v", err)
	}
	k := map[string]int{}
	for _, e := range ents {
		l, err := os.Readlink("/proc/self/fd/" + e.Name())
		if err != nil {
			continue // the ReadDir's own descriptor, closed meanwhile
		}
		k["all"]++
		switch {
		case strings.HasPrefix(l, "socket:"):
			k["socket"]++
		case l == "anon_inode:[eventpoll]":
			k["epoll"]++
		case l == "anon_inode:[io_uring]":
			k["io_uring"]++
		case l == "anon_inode:[eventfd]":
			k["eventfd"]++
		}
	}
	return k
}

// adaptiveStarts1589 are the adaptive engine's two start engines.
var adaptiveStarts1589 = []struct {
	env string
	io  bool
}{{"epoll", false}, {"io_uring", true}}

// TestRefusedAdaptiveStartLeavesNothing1589: twenty adaptive starts refused
// on an address a plain listener holds leave no socket, epoll descriptor,
// io_uring ring, eventfd or goroutine behind, on either start engine. The
// counts are taken after one refused start (whatever the first start builds
// once for the process stays out of them) and compared after a settle step.
func TestRefusedAdaptiveStartLeavesNothing1589(t *testing.T) {
	const n = 20
	for _, st := range adaptiveStarts1589 {
		t.Run(st.env, func(t *testing.T) {
			if st.io {
				wdSkipUnlessIOUring(t)
			}
			t.Setenv("CELERIS_ADAPTIVE_START", st.env)
			owner, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = owner.Close() }()
			addr := owner.Addr().String()
			start := func() error {
				return New(Config{Engine: Adaptive, Workers: 2, Addr: addr}).Start()
			}
			if err := start(); !errors.Is(err, ErrAddrInUse) {
				t.Fatalf("PREMISE: an adaptive start beside a net.Listen listener: %v, want ErrAddrInUse", err)
			}
			settle := func() (map[string]int, int) {
				runtime.GC()
				time.Sleep(100 * time.Millisecond)
				return fdKinds1589(t), runtime.NumGoroutine()
			}
			f0, g0 := settle()
			for i := range n {
				if err := start(); !errors.Is(err, ErrAddrInUse) {
					t.Fatalf("start %d: %v, want ErrAddrInUse", i, err)
				}
			}
			// The settle step: goroutines that are ending and descriptors a
			// finalizer closes get up to 3 s.
			f1, g1 := settle()
			for dl := time.Now().Add(3 * time.Second); (f1["all"] > f0["all"] || g1 > g0) && time.Now().Before(dl); {
				f1, g1 = settle()
			}
			t.Logf("celeris1589 refused adaptive starts: start=%s n=%d descriptors before %v after %v, goroutines before %d after %d", st.env, n, f0, f1, g0, g1)
			for _, kind := range []string{"all", "socket", "epoll", "io_uring", "eventfd"} {
				if f1[kind] > f0[kind] {
					t.Errorf("%d refused starts left %d %s descriptor(s) open (%d before, %d after)", n, f1[kind]-f0[kind], kind, f0[kind], f1[kind])
				}
			}
			if g1 > g0 {
				t.Errorf("%d refused starts left %d goroutine(s) running (%d before, %d after)", n, g1-g0, g0, g1)
			}
		})
	}
}

// listeners1589 is the number of sockets the kernel lists as LISTEN on local
// port (/proc/net/tcp and tcp6, state 0A); -1 when neither file can be read.
func listeners1589(port int) int {
	suffix := fmt.Sprintf(":%04X", port)
	n, read := 0, false
	for _, file := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		read = true
		for _, line := range strings.Split(string(b), "\n") {
			if f := strings.Fields(line); len(f) > 3 && f[3] == "0A" && strings.HasSuffix(f[1], suffix) {
				n++
			}
		}
	}
	if !read {
		return -1
	}
	return n
}

// TestRefusedStartTakesNoConnection1589: a start refused because another
// listener holds the address is refused before any listener of ours exists
// there, so it never takes a connection. The fixture is a listener that SHARES
// (SO_REUSEPORT, this user): a socket of ours that listened beside it, even
// for a moment, would join its group and take a share of the connections.
// While twenty refused starts run, on every native engine (adaptive on both
// start engines), a client dials in a loop and every connection must be the
// fixture's (it answers "fixture"), and the kernel must never list more than
// one listening socket on the port.
func TestRefusedStartTakesNoConnection1589(t *testing.T) {
	const n = 20
	type arm struct {
		name, start string
		e           EngineType
		io          bool
	}
	arms := []arm{{"epoll", "", Epoll, false}, {"io_uring", "", IOUring, true}}
	for _, st := range adaptiveStarts1589 {
		arms = append(arms, arm{"adaptive-on-" + st.env, st.env, Adaptive, st.io})
	}
	for _, a := range arms {
		t.Run(a.name, func(t *testing.T) {
			if a.io {
				wdSkipUnlessIOUring(t)
			}
			if a.start != "" {
				t.Setenv("CELERIS_ADAPTIVE_START", a.start)
			}
			lc := net.ListenConfig{Control: func(_, _ string, rc syscall.RawConn) error {
				var serr error
				if err := rc.Control(func(fd uintptr) {
					serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
				}); err != nil {
					return err
				}
				return serr
			}}
			fix, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = fix.Close() }()
			addr := fix.Addr().String()
			port := fix.Addr().(*net.TCPAddr).Port
			go func() {
				for {
					c, err := fix.Accept()
					if err != nil {
						return
					}
					_, _ = io.WriteString(c, "fixture\n")
					_ = c.Close()
				}
			}()

			stop := make(chan struct{})
			var wg sync.WaitGroup
			var dials, fixture, otherAns atomic.Int64
			var maxListen atomic.Int64
			var firstOther atomic.Pointer[string]
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					if l := int64(listeners1589(port)); l > maxListen.Load() {
						maxListen.Store(l)
					}
				}
			})
			wg.Go(func() {
				for {
					select {
					case <-stop:
						return
					default:
					}
					c, err := net.DialTimeout("tcp", addr, 2*time.Second)
					dials.Add(1)
					if err == nil {
						_ = c.SetDeadline(time.Now().Add(2 * time.Second))
						// A server of ours would wait for a request: send one.
						_, _ = io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n")
						line, rerr := bufio.NewReader(c).ReadString('\n')
						_ = c.Close()
						if rerr == nil && line == "fixture\n" {
							fixture.Add(1)
							continue
						}
						err = fmt.Errorf("answered %q, %v", line, rerr)
					}
					otherAns.Add(1)
					s := err.Error()
					firstOther.CompareAndSwap(nil, &s)
				}
			})
			refused := 0
			for i := range n {
				err := New(Config{Engine: a.e, Workers: 2, Addr: addr}).Start()
				if !errors.Is(err, ErrAddrInUse) {
					close(stop)
					wg.Wait()
					t.Fatalf("start %d beside a sharing listener: %v, want ErrAddrInUse", i, err)
				}
				refused++
			}
			close(stop)
			wg.Wait()
			fo := ""
			if p := firstOther.Load(); p != nil {
				fo = *p
			}
			t.Logf("celeris1589 refused start takes nothing: engine=%s refused=%d dials=%d fixture=%d other=%d first_other=%q max_listeners_on_port=%d",
				a.name, refused, dials.Load(), fixture.Load(), otherAns.Load(), fo, maxListen.Load())
			if dials.Load() == 0 {
				t.Fatal("PREMISE: the client made no connection during the refused starts")
			}
			if otherAns.Load() != 0 {
				t.Errorf("%d of %d connections during the refused starts were not the fixture's (first: %s): a socket of ours listened", otherAns.Load(), dials.Load(), fo)
			}
			if m := maxListen.Load(); m != 1 {
				t.Errorf("the kernel listed up to %d listening sockets on port %s during the refused starts, want 1 (the fixture's)", m, strconv.Itoa(port))
			}
		})
	}
}
