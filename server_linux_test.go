//go:build linux

package celeris

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/limit"
	"github.com/goceleris/celeris/internal/nativetest"
)

// ---- from handoff_1589_linux_test.go ----

// The restart hand-off of the docs (graceful-shutdown, "Zero-downtime restart
// via socket handoff"), run as the docs write it, on every engine
// (celeris#1589): the old process listens with net.Listen on its first start
// (celeris.InheritListener returned nil), keeps the listener's file to hand
// on, and serves through StartWithListenerAndContext with Config.Addr empty.
// At the restart it starts the new process with that file and
// CELERIS_LISTENER_FD in its environment; the new process takes it with
// InheritListener and starts the same way. Once the new process serves, the
// old one drains and exits. A client opens new connections the whole time.
// That works on std only; on the native engines the old process's own start
// is refused with an error that says why and that the std engine is the way
// to serve a socket shared with another process (celeris#1654).

const handoffEnv1589 = "CELERIS_LISTENER_FD"

var handoffEngines1589 = map[string]EngineType{"std": Std, "epoll": Epoll, "io_uring": IOUring, "adaptive": Adaptive}

// handoffServe1589 is the server side of the recipe, in a child process: it
// takes the inherited listener or listens, serves, and reports on stdout.
// The old process (role old) also keeps the listener's file, starts the new
// process on "restart" (stdin), and drains on "drain".
func handoffServe1589(role string) {
	say := func(format string, args ...any) {
		fmt.Printf("HANDOFF %s pid=%d "+format+"\n", append([]any{role, os.Getpid()}, args...)...)
	}
	e := handoffEngines1589[os.Getenv("CELERIS_HANDOFF_ENGINE")]
	ln, err := InheritListener(handoffEnv1589)
	if err != nil {
		say("START-ERROR inherit: %v", err)
		return
	}
	if ln == nil {
		if ln, err = net.Listen("tcp", os.Getenv("CELERIS_HANDOFF_ADDR")); err != nil {
			say("START-ERROR listen: %v", err)
			return
		}
	}
	var f *os.File
	if role == "old" {
		// The recipe's step 1: the old process keeps its listener's file to hand
		// on. It must take it before the start: the native engines close the
		// listener they are given.
		if f, err = ln.(*net.TCPListener).File(); err != nil {
			say("START-ERROR file: %v", err)
			return
		}
	}
	s := New(Config{Engine: e, Workers: 2, ShutdownTimeout: 10 * time.Second})
	s.GET("/who", func(c *Context) error { return c.String(http.StatusOK, "%s", role) })
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
	for dl := time.Now().Add(20 * time.Second); s.Addr() == nil; time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-done:
			say("START-ERROR %v", err)
			return
		default:
		}
		if time.Now().After(dl) {
			say("START-ERROR no address after 20 s")
			return
		}
	}
	say("READY")
	if role == "old" {
		in := bufio.NewScanner(os.Stdin)
		for in.Scan() {
			switch in.Text() {
			case "restart":
				cmd := exec.Command(os.Args[0], "-test.run=^TestHandoffChild1589$", "-test.count=1")
				cmd.Env = append(os.Environ(), "CELERIS_HANDOFF_ROLE=new", handoffEnv1589+"=3")
				cmd.ExtraFiles = []*os.File{f}
				cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
				if err := cmd.Start(); err != nil {
					say("SPAWN-ERROR %v", err)
					continue
				}
				say("SPAWNED new=%d", cmd.Process.Pid)
				_ = f.Close()
				go func() { _ = cmd.Wait() }()
			case "drain":
				cancel()
			}
			if ctx.Err() != nil {
				break
			}
		}
	}
	err = <-done
	say("EXITED err=%v", err)
}

// TestHandoffChild1589 is the old or the new process of
// TestInheritedListenerHandOff1589. Without CELERIS_HANDOFF_ROLE it does nothing.
func TestHandoffChild1589(t *testing.T) {
	if role := os.Getenv("CELERIS_HANDOFF_ROLE"); role != "" {
		handoffServe1589(role)
	}
}

// handoffLoad1589 opens new connections to addr until stop, each with one
// GET /who and Connection: close, and counts what happened.
type handoffLoad1589 struct {
	old, new, refused, lost, other atomic.Int64
	firstErr                       atomic.Value
}

func (l *handoffLoad1589) run(addr string, stop <-chan struct{}, wg *sync.WaitGroup) {
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				c, err := net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					if errors.Is(err, syscall.ECONNREFUSED) {
						l.refused.Add(1)
					} else {
						l.other.Add(1)
						l.firstErr.CompareAndSwap(nil, err.Error())
					}
					time.Sleep(time.Millisecond)
					continue
				}
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				_, _ = io.WriteString(c, "GET /who HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
				resp, err := http.ReadResponse(bufio.NewReader(c), nil)
				if err == nil {
					b, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					switch string(b) {
					case "old":
						l.old.Add(1)
					case "new":
						l.new.Add(1)
					default:
						l.other.Add(1)
					}
				} else {
					l.lost.Add(1) // connected, no answer: reset or EOF
					l.firstErr.CompareAndSwap(nil, err.Error())
				}
				_ = c.Close()
				time.Sleep(time.Millisecond)
			}
		})
	}
}

func TestInheritedListenerHandOff1589(t *testing.T) {
	for _, name := range []string{"std", "epoll", "io_uring", "adaptive"} {
		t.Run(name, func(t *testing.T) {
			if name == "io_uring" {
				wdSkipUnlessIOUring(t)
			}
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := ln.Addr().String()
			_ = ln.Close()

			old := exec.Command(os.Args[0], "-test.run=^TestHandoffChild1589$", "-test.count=1")
			old.Env = append(os.Environ(), "CELERIS_HANDOFF_ROLE=old", "CELERIS_HANDOFF_ENGINE="+name, "CELERIS_HANDOFF_ADDR="+addr)
			stdin, _ := old.StdinPipe()
			stdout, _ := old.StdoutPipe()
			old.Stderr = os.Stderr
			if err := old.Start(); err != nil {
				t.Fatal(err)
			}
			lines := make(chan string, 64)
			go func() {
				sc := bufio.NewScanner(stdout)
				for sc.Scan() {
					if strings.HasPrefix(sc.Text(), "HANDOFF ") {
						lines <- sc.Text()
					}
				}
				close(lines)
			}()
			var newPid int
			t.Cleanup(func() {
				_ = stdin.Close()
				if newPid > 0 {
					_ = syscall.Kill(newPid, syscall.SIGTERM)
				}
				_ = old.Process.Kill()
				_ = old.Wait()
			})
			var seen []string
			wait := func(prefix string, d time.Duration) (string, bool) {
				dl := time.After(d)
				for {
					select {
					case l, ok := <-lines:
						if !ok {
							return "", false
						}
						seen = append(seen, l)
						if strings.HasPrefix(l, prefix) {
							return l, true
						}
						if strings.Contains(l, "START-ERROR") || strings.Contains(l, "SPAWN-ERROR") {
							return l, false
						}
					case <-dl:
						return "", false
					}
				}
			}
			l0, ok := wait("HANDOFF old pid=", 30*time.Second)
			if name != "std" {
				// The descriptor hand-off cannot work on the native engines: the
				// old process's kept copy of its listener keeps a socket without
				// SO_REUSEPORT listening, and no loop can bind beside it (the same
				// on main and v1.5.11). The start must fail and say so, naming
				// the std engine as the way to serve a shared socket (celeris#1589,
				// celeris#1654).
				if ok && strings.HasSuffix(l0, "READY") {
					t.Fatalf("the old process started on %s although it keeps a copy of its listener: %s", name, l0)
				}
				for _, want := range []string{"still open elsewhere", "The std engine is the way to serve a socket shared with another process", "std engine only"} {
					if !strings.Contains(l0, want) {
						t.Errorf("the start error does not say %q: %s", want, l0)
					}
				}
				// celeris#1654: Config.ReusePort cannot serve a socket that is
				// still open in another process, and the text does not offer it.
				if strings.Contains(l0, "ReusePort") {
					t.Errorf("the start error sends the reader to Config.ReusePort for a socket open elsewhere: %s", l0)
				}
				t.Logf("celeris1589 handoff: engine=%s old start refused as designed: %s", name, l0)
				return
			}
			if !ok || !strings.HasSuffix(l0, "READY") {
				t.Fatalf("the old process did not start (%s): %v", l0, seen)
			}

			var load handoffLoad1589
			stop := make(chan struct{})
			var wg sync.WaitGroup
			load.run(addr, stop, &wg)
			report := func(stage string) {
				wg.Wait()
				fe, _ := load.firstErr.Load().(string)
				t.Logf("celeris1589 handoff: engine=%s stage=%s answers old=%d new=%d refused=%d lost=%d other=%d first_err=%q lines=%q",
					name, stage, load.old.Load(), load.new.Load(), load.refused.Load(), load.lost.Load(), load.other.Load(), fe, seen)
			}

			time.Sleep(300 * time.Millisecond)
			_, _ = io.WriteString(stdin, "restart\n")
			l, ok := wait("HANDOFF new pid=", 30*time.Second)
			if !ok || !strings.HasSuffix(l, "READY") {
				close(stop)
				report("new-did-not-start")
				t.Fatalf("the new process did not start by the documented hand-off while the old one listens: %s", l)
			}
			newPid, _ = strconv.Atoi(strings.Fields(strings.TrimPrefix(l, "HANDOFF new pid="))[0])
			time.Sleep(300 * time.Millisecond)
			_, _ = io.WriteString(stdin, "drain\n")
			if l, ok := wait("HANDOFF old pid=", 30*time.Second); !ok || !strings.Contains(l, "EXITED") {
				t.Errorf("the old process did not drain and exit: %s", l)
			}
			time.Sleep(500 * time.Millisecond)
			close(stop)
			report("done")
			_ = syscall.Kill(newPid, syscall.SIGTERM)
			if l, ok := wait("HANDOFF new pid=", 30*time.Second); !ok || !strings.Contains(l, "EXITED") {
				t.Errorf("the new process did not exit on SIGTERM: %s", l)
			}
			newPid = 0
			// std hands the socket itself over, so nothing is refused; its own
			// Shutdown (net/http) can drop a request in flight on a connection it
			// closes, as every std control of celeris#1589 shows (2 of ~2,400 in
			// one run), so the lost count is reported, not judged.
			if load.refused.Load() != 0 || load.other.Load() != 0 {
				t.Errorf("during the hand-off %d connections were refused, %d failed otherwise", load.refused.Load(), load.other.Load())
			}
			if load.old.Load() == 0 || load.new.Load() == 0 {
				t.Errorf("answers old=%d new=%d: both processes should have served", load.old.Load(), load.new.Load())
			}
		})
	}
}

// ---- from inherit_pass_1589_linux_test.go ----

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

// ---- from refused_start_1589_linux_test.go ----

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

// ---- from restart_1589_linux_test.go ----

// celeris#1589, the native restart without a passed descriptor: an OLD
// process serves; a NEW process starts on the same address with
// Config.ReusePort while the old one serves; both accept for a while; the old
// one shuts down gracefully. Clients open new connections and send requests
// on kept-alive ones the whole time. The test counts, per round, refused and
// reset connections and requests sent but never answered, with the time of
// each failure relative to the old process's SIGTERM.
//
// Two arms: "main" (the old process started with the default, no ReusePort;
// only the new one sets it) and "both" (both set it).

func restartChild1589() {
	role := os.Getenv("CELERIS_RESTART_ROLE")
	say := func(format string, args ...any) {
		fmt.Printf("RESTART %s pid=%d "+format+"\n", append([]any{role, os.Getpid()}, args...)...)
	}
	e := handoffEngines1589[os.Getenv("CELERIS_RESTART_ENGINE")]
	drains := &drainLog1589{}
	s := New(Config{
		Engine: e, Workers: 2, Addr: os.Getenv("CELERIS_RESTART_ADDR"),
		ReusePort:       os.Getenv("CELERIS_RESTART_REUSEPORT") == "1",
		ShutdownTimeout: 10 * time.Second,
		Logger:          slog.New(drains),
	})
	s.GET("/who", func(c *Context) error { return c.String(http.StatusOK, "%s", role) })
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.StartWithContext(ctx) }()
	for dl := time.Now().Add(20 * time.Second); s.Addr() == nil; time.Sleep(2 * time.Millisecond) {
		select {
		case err := <-done:
			say("START-ERROR %v", err)
			return
		default:
		}
		if time.Now().After(dl) {
			say("START-ERROR no address after 20 s")
			return
		}
	}
	say("READY")
	<-ctx.Done()
	say("TERM")
	err := <-done
	accepts, reqs := int64(-1), int64(-1)
	if info := s.EngineInfo(); info != nil {
		accepts, reqs = int64(info.Metrics.AcceptCount), int64(info.Metrics.RequestCount)
	}
	say("EXITED accepts=%d requests=%d left_at_close=%d drain_accepted=%d err=%v", accepts, reqs, drains.left.Load(), drains.accepted.Load(), err)
}

func TestRestartChild1589(t *testing.T) {
	if os.Getenv("CELERIS_RESTART_ROLE") != "" {
		restartChild1589()
	}
}

// restartProc1589 is one server process of a round.
type restartProc1589 struct {
	cmd   *exec.Cmd
	lines chan string
}

func startRestartProc1589(t *testing.T, role, engine, addr string, reuse bool) *restartProc1589 {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestRestartChild1589$", "-test.count=1")
	r := "0"
	if reuse {
		r = "1"
	}
	cmd.Env = append(os.Environ(), "CELERIS_RESTART_ROLE="+role, "CELERIS_RESTART_ENGINE="+engine,
		"CELERIS_RESTART_ADDR="+addr, "CELERIS_RESTART_REUSEPORT="+r)
	out, _ := cmd.StdoutPipe()
	cmd.Stderr = io.Discard
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	p := &restartProc1589{cmd: cmd, lines: make(chan string, 16)}
	go func() {
		sc := bufio.NewScanner(out)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "RESTART ") {
				p.lines <- sc.Text()
			}
		}
		close(p.lines)
		_ = cmd.Wait()
	}()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	return p
}

func (p *restartProc1589) wait(word string, d time.Duration) (string, bool) {
	dl := time.After(d)
	for {
		select {
		case l, ok := <-p.lines:
			if !ok {
				return "closed", false
			}
			if strings.Contains(l, word) {
				return l, true
			}
			if strings.Contains(l, "START-ERROR") {
				return l, false
			}
		case <-dl:
			return "timeout", false
		}
	}
}

// restartCounts1589 is what the clients saw in one round.
type restartCounts1589 struct {
	mu               sync.Mutex
	okOld, okNew     int
	refused          int // new connection refused
	newReset, newEOF int // new connection accepted by the kernel, request never answered: RST / EOF
	kaReset, kaEOF   int // request sent on a kept-alive connection, never answered: RST / EOF
	kaClosedByServer int // a response said Connection: close (the client reconnects; not a failure)
	dials            int // connections the client established
	hsReset          int // connect(2) itself reset: the handshake was in flight when a listener closed
	other            int
	failAt           []string // kind@ms relative to the old process's SIGTERM
	term             atomic.Int64
	firstOther       string
}

func (c *restartCounts1589) fail(kind string) {
	at := "pre"
	if t0 := c.term.Load(); t0 != 0 {
		at = strconv.FormatInt((time.Now().UnixNano()-t0)/1e6, 10) + "ms"
	}
	c.failAt = append(c.failAt, kind+"@"+at)
}

func classify1589(err error) string {
	switch {
	case errors.Is(err, syscall.ECONNRESET):
		return "reset"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "eof"
	}
	return "other"
}

func restartLoad1589(addr string, c *restartCounts1589, stop <-chan struct{}, wg *sync.WaitGroup) {
	answer := func(b string) {
		switch b {
		case "old":
			c.okOld++
		case "new":
			c.okNew++
		default:
			c.other++
		}
	}
	// New connections, one request each.
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
				if err != nil {
					c.mu.Lock()
					if errors.Is(err, syscall.ECONNREFUSED) {
						c.refused++
						c.fail("refused")
					} else if errors.Is(err, syscall.ECONNRESET) {
						c.hsReset++ // connect(2) reset: handshake in flight at a close (kernel window)
						c.fail("handshake-reset")
					} else {
						c.other++
						c.fail("dial-other")
					}
					c.mu.Unlock()
					time.Sleep(time.Millisecond)
					continue
				}
				c.mu.Lock()
				c.dials++
				c.mu.Unlock()
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				_, werr := io.WriteString(conn, "GET /who HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
				resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
				c.mu.Lock()
				if werr == nil && err == nil {
					b, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					answer(string(b))
				} else {
					if err == nil {
						err = werr
					}
					switch classify1589(err) {
					case "reset":
						c.newReset++
						c.fail("new-reset")
					case "eof":
						c.newEOF++
						c.fail("new-eof")
					default:
						c.other++
						c.fail("new-other")
						if c.firstOther == "" {
							c.firstOther = err.Error()
						}
					}
				}
				c.mu.Unlock()
				_ = conn.Close()
				time.Sleep(time.Millisecond)
			}
		})
	}
	// Kept-alive connections, requests back to back.
	for range 3 {
		wg.Go(func() {
			var conn net.Conn
			var br *bufio.Reader
			defer func() {
				if conn != nil {
					_ = conn.Close()
				}
			}()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if conn == nil {
					var err error
					conn, err = net.DialTimeout("tcp", addr, 2*time.Second)
					if err != nil {
						c.mu.Lock()
						if errors.Is(err, syscall.ECONNREFUSED) {
							c.refused++
							c.fail("refused")
						} else if errors.Is(err, syscall.ECONNRESET) {
							c.hsReset++ // connect(2) reset: handshake in flight at a close (kernel window)
							c.fail("handshake-reset")
						} else {
							c.other++
							c.fail("dial-other")
						}
						c.mu.Unlock()
						conn = nil
						time.Sleep(time.Millisecond)
						continue
					}
					br = bufio.NewReader(conn)
					c.mu.Lock()
					c.dials++
					c.mu.Unlock()
				}
				_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
				_, werr := io.WriteString(conn, "GET /who HTTP/1.1\r\nHost: x\r\n\r\n")
				var resp *http.Response
				err := werr
				if err == nil {
					resp, err = http.ReadResponse(br, nil)
				}
				c.mu.Lock()
				if err == nil {
					b, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					answer(string(b))
					if resp.Close {
						c.kaClosedByServer++
						_ = conn.Close()
						conn = nil
					}
				} else {
					switch classify1589(err) {
					case "reset":
						c.kaReset++
						c.fail("ka-reset")
					case "eof":
						c.kaEOF++
						c.fail("ka-eof")
					default:
						c.other++
						c.fail("ka-other")
						if c.firstOther == "" {
							c.firstOther = err.Error()
						}
					}
					_ = conn.Close()
					conn = nil
				}
				c.mu.Unlock()
				time.Sleep(time.Millisecond)
			}
		})
	}
}

// exitAccepts1589 reads accepts=N from a process's EXITED line; -1 if absent.
func exitAccepts1589(line string) int { return exitField1589(line, " accepts=") }

// exitField1589 reads the number after key in a process's EXITED line; -1 if
// absent.
func exitField1589(line, key string) int {
	_, rest, ok := strings.Cut(line, key)
	if !ok {
		return -1
	}
	n, err := strconv.Atoi(strings.Fields(rest)[0])
	if err != nil {
		return -1
	}
	return n
}

// TestNativeRestartWithReusePort1589 is the restart of a native server without
// a passed descriptor: the new process starts with ReusePort while the old one
// serves, then the old one shuts down gracefully, its listeners emptying their
// accept queues once before they close (celeris#1589).
//
// STRICT, the facts of the restart: the new process starts beside the old one
// and serves in every round, no connection is refused, the old process drains
// and exits, and no new connection the old process accepted goes unanswered
// (new-connection requests not answered, minus the connections no process
// accepted: a lower bound, so the kernel's window never fails it).
//
// REPORTED, never asserted, per engine beside the std cell of the same run
// (std reports only its own losses: it has no AcceptCount):
//   - queued_and_reset: connections still in an old listener's accept queue
//     at its close, which the close resets (the engines' Debug record,
//     left_at_close);
//   - inflight_lost: connections lost in the kernel's window at the close, a
//     handshake still in progress or held back by TCP_DEFER_ACCEPT: the ones
//     the client saw established that no process accepted, less
//     queued_and_reset, plus connect(2) calls that were reset;
//   - ka_lost: requests sent on kept-alive connections the old process closed,
//     never answered (the HTTP/1.1 keep-alive race, celeris#1591).
//
// Rounds per cell: CELERIS_1589_RESTART_ROUNDS (default 20). Cells:
// CELERIS_1589_RESTART_CELLS, comma-separated engine/arm, "main" (the old
// process on the default, only the new one sets ReusePort) or "both"; std has
// only "both" (its listener has SO_REUSEPORT only with the option).
func TestNativeRestartWithReusePort1589(t *testing.T) {
	rounds := 20
	if v, err := strconv.Atoi(os.Getenv("CELERIS_1589_RESTART_ROUNDS")); err == nil && v > 0 {
		rounds = v
	}
	cells := []string{"std/both", "epoll/main", "epoll/both", "io_uring/main", "io_uring/both", "adaptive/main", "adaptive/both"}
	if v := os.Getenv("CELERIS_1589_RESTART_CELLS"); v != "" {
		cells = strings.Split(v, ",")
	}
	kaMean := map[string]float64{}
	stdLost := map[string]int{}
	for _, cell := range cells {
		eng, arm, _ := strings.Cut(cell, "/")
		t.Run(eng+"/"+arm, func(t *testing.T) {
			if eng == "io_uring" {
				wdSkipUnlessIOUring(t)
			}
			var tot restartCounts1589
			neverAccepted, queuedReset, served := 0, 0, 0
			for round := range rounds {
				addr := "127.0.0.1:" + strconv.Itoa(port1589(t))
				old := startRestartProc1589(t, "old", eng, addr, arm == "both")
				if l, ok := old.wait("READY", 30*time.Second); !ok {
					t.Fatalf("round %d: the old process did not start: %s", round, l)
				}
				var c restartCounts1589
				stop := make(chan struct{})
				var wg sync.WaitGroup
				restartLoad1589(addr, &c, stop, &wg)
				time.Sleep(200 * time.Millisecond)
				nw := startRestartProc1589(t, "new", eng, addr, true)
				if l, ok := nw.wait("READY", 30*time.Second); !ok {
					close(stop)
					wg.Wait()
					t.Fatalf("round %d: the new process did not start beside the old one (ReusePort set): %s", round, l)
				}
				time.Sleep(300 * time.Millisecond)
				c.term.Store(time.Now().UnixNano())
				_ = old.cmd.Process.Signal(syscall.SIGTERM)
				oldExit, ok := old.wait("EXITED", 30*time.Second)
				if !ok {
					t.Errorf("round %d: the old process did not drain and exit: %s", round, oldExit)
				}
				drainMs := (time.Now().UnixNano() - c.term.Load()) / 1e6
				time.Sleep(300 * time.Millisecond)
				close(stop)
				wg.Wait()
				_ = nw.cmd.Process.Signal(syscall.SIGTERM)
				newExit, _ := nw.wait("EXITED", 30*time.Second)
				na, qr := 0, 0
				if eng != "std" { // std reports no AcceptCount
					if oa, nwa := exitAccepts1589(oldExit), exitAccepts1589(newExit); oa >= 0 && nwa >= 0 {
						na = c.dials - oa - nwa
					}
					qr = max(exitField1589(oldExit, " left_at_close="), 0)
				}
				neverAccepted += na
				queuedReset += qr
				if c.okNew > 0 {
					served++
				}
				t.Logf("celeris1589 restart: engine=%s arm=%s round=%d dials=%d never_accepted=%d queued_and_reset=%d ok_old=%d ok_new=%d refused=%d handshake_reset=%d new_reset=%d new_eof=%d ka_reset=%d ka_eof=%d other=%d ka_closed_by_server=%d old_drain_ms=%d failures=%v first_other=%q old_exit=%q new_exit=%q",
					eng, arm, round, c.dials, na, qr, c.okOld, c.okNew, c.refused, c.hsReset, c.newReset, c.newEOF, c.kaReset, c.kaEOF, c.other, c.kaClosedByServer, drainMs, c.failAt, c.firstOther, oldExit, newExit)
				tot.okOld += c.okOld
				tot.okNew += c.okNew
				tot.refused += c.refused
				tot.newReset += c.newReset
				tot.newEOF += c.newEOF
				tot.kaReset += c.kaReset
				tot.kaEOF += c.kaEOF
				tot.other += c.other
				tot.kaClosedByServer += c.kaClosedByServer
				tot.hsReset += c.hsReset
			}
			ka := float64(tot.kaReset+tot.kaEOF) / float64(rounds)
			kaMean[cell] = ka
			newLost := tot.newReset + tot.newEOF
			inflight := tot.hsReset + max(neverAccepted-queuedReset, 0)
			acceptedUnanswered := max(newLost-neverAccepted, 0)
			if eng == "std" {
				// No AcceptCount: std's new-connection losses cannot be split,
				// and are reported as they are.
				stdLost[cell] = newLost
				inflight, acceptedUnanswered, queuedReset = tot.hsReset, -1, -1
			}
			t.Logf("celeris1589 restart TOTAL: engine=%s arm=%s rounds=%d ok_old=%d ok_new=%d refused=%d queued_and_reset=%d inflight_lost=%d handshake_reset=%d never_accepted=%d ka_lost=%d ka_lost_per_round=%.2f new_lost=%d new_reset=%d new_eof=%d accepted_unanswered=%d other=%d ka_closed_by_server=%d",
				eng, arm, rounds, tot.okOld, tot.okNew, tot.refused, queuedReset, inflight, tot.hsReset, neverAccepted, tot.kaReset+tot.kaEOF, ka, newLost, tot.newReset, tot.newEOF, acceptedUnanswered, tot.other, tot.kaClosedByServer)
			if std, ok := kaMean["std/both"]; ok && eng != "std" {
				t.Logf("celeris1589 restart beside std: %s ka_lost_per_round=%.2f, std %.2f; std new-connection losses %d (celeris#1591)", cell, ka, std, stdLost["std/both"])
			}
			if tot.refused != 0 {
				t.Errorf("across the restart: %d connections refused; want 0 (the new process shares the address)", tot.refused)
			}
			if served != rounds {
				t.Errorf("the new process answered in %d of %d rounds; want every round", served, rounds)
			}
			if eng != "std" && acceptedUnanswered != 0 {
				t.Errorf("across the restart: at least %d new connections accepted and not answered (%d lost after their handshake, %d never accepted by either process); want 0", acceptedUnanswered, newLost, neverAccepted)
			}
		})
	}
}

// ---- from reuseport_1589_linux_test.go ----

// celeris#1589: a native server (epoll, io_uring, adaptive) refuses to start on
// an address another socket already listens on, as std (net.Listen) does, and
// Config.ReusePort lets servers share an address on purpose. Every test here
// runs each native engine, with std as the reference where std has a meaning.

var allEngines1589 = []EngineType{Std, Epoll, IOUring, Adaptive}
var nativeEngines1589 = []EngineType{Epoll, IOUring, Adaptive}

// srv1589 is a server started by start1589.
type srv1589 struct {
	s    *Server
	addr string // the address it serves on, as Server.Addr reports it
	done chan error
	once sync.Once
}

func (r *srv1589) stop(t *testing.T) {
	t.Helper()
	r.once.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = r.s.Shutdown(ctx)
		select {
		case <-r.done:
		case <-time.After(15 * time.Second):
			t.Errorf("the server on %s did not stop", r.addr)
		}
	})
}

// start1589 starts a server that answers GET /who with name, on cfg.Addr (or
// on ln when it is not nil), and waits until it serves or its start fails.
// A start error is returned, not reported. A started server is stopped at
// the end of the test.
func start1589(t *testing.T, e EngineType, name string, cfg Config, ln net.Listener) (*srv1589, error) {
	t.Helper()
	cfg.Engine = e
	if cfg.Workers == 0 {
		cfg.Workers = 2
	}
	s := New(cfg)
	s.GET("/who", func(c *Context) error { return c.String(http.StatusOK, "%s", name) })
	r := &srv1589{s: s, done: make(chan error, 1)}
	go func() {
		if ln != nil {
			r.done <- s.StartWithListener(ln)
		} else {
			r.done <- s.Start()
		}
	}()
	for dl := time.Now().Add(20 * time.Second); time.Now().Before(dl); time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-r.done:
			if err == nil {
				err = errors.New("Start returned nil before the server served")
			}
			return nil, err
		default:
		}
		if a := s.Addr(); a != nil {
			r.addr = a.String()
			t.Cleanup(func() { r.stop(t) })
			return r, nil
		}
	}
	r.stop(t)
	t.Fatalf("%v (%s) on %q: no address after 20 s", e, name, cfg.Addr)
	return nil, nil
}

// mustStart1589 is start1589 for a start that must succeed. An io_uring server
// that cannot get a ring here skips unless CELERIS_REQUIRE_IOURING_WORKERS=1.
func mustStart1589(t *testing.T, e EngineType, name string, cfg Config, ln net.Listener) *srv1589 {
	t.Helper()
	r, err := start1589(t, e, name, cfg, ln)
	if err != nil {
		if e == IOUring && os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") != "1" && !errors.Is(err, ErrAddrInUse) &&
			(errors.Is(err, syscall.ENOMEM) || strings.Contains(err.Error(), "cannot allocate memory")) {
			t.Skipf("io_uring %s did not get a ring here (memlock): %v", name, err)
		}
		t.Fatalf("%v (%s) on %q did not start: %v", e, name, cfg.Addr, err)
	}
	return r
}

// requireEngine1589 skips an io_uring arm where io_uring cannot run at all,
// or fails it under CELERIS_REQUIRE_IOURING_WORKERS=1.
func requireEngine1589(t *testing.T, e EngineType) {
	t.Helper()
	if e == IOUring {
		wdSkipUnlessIOUring(t)
	}
}

// who1589 opens a new connection to addr, asks GET /who with Connection:
// close (so the server closes first and its end goes to TIME_WAIT), and
// returns the body.
func who1589(addr string) (string, error) {
	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, "GET /who HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil {
		return "", err
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("status %d", resp.StatusCode)
	}
	return string(b), err
}

// names1589 dials addr n times on new connections and counts the answers.
func names1589(t *testing.T, addr string, n int) map[string]int {
	t.Helper()
	got := map[string]int{}
	for range n {
		name, err := who1589(addr)
		if err != nil {
			t.Fatalf("GET %s/who: %v", addr, err)
		}
		got[name]++
	}
	return got
}

// port1589 picks a port that both 127.0.0.1 and the wildcard of both families
// leave free now.
func port1589(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	p := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return p
}

// checkRefused1589 checks a refused start's error: the sentinel, EADDRINUSE,
// the address and the option named in the text.
func checkRefused1589(t *testing.T, b EngineType, addr string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%v started on %s beside a listener; want a refusal", b, addr)
	}
	if !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("%v on %s: error %q does not match syscall.EADDRINUSE", b, addr, err)
	}
	if !errors.Is(err, ErrAddrInUse) {
		t.Errorf("%v on %s: error %q does not match ErrAddrInUse", b, addr, err)
	}
	msg := err.Error()
	for _, want := range []string{strconv.Quote(addr), "another listener holds the address", "Config.ReusePort"} {
		if !strings.Contains(msg, want) {
			t.Errorf("%v on %s: error %q does not say %q", b, addr, msg, want)
		}
	}
}

// TestRestartAtOnceIsNotRefused1589 is the regression that would hurt most: a
// server stopped and started again at once on its fixed port, with the ends of
// the connections it closed still in TIME_WAIT and a keep-alive connection
// open at the stop, must start, every time.
func TestRestartAtOnceIsNotRefused1589(t *testing.T) {
	const rounds = 25
	for _, e := range allEngines1589 {
		t.Run(e.String(), func(t *testing.T) {
			requireEngine1589(t, e)
			port := port1589(t)
			addr := ":" + strconv.Itoa(port)
			var worst time.Duration
			for i := range rounds {
				t0 := time.Now()
				r := mustStart1589(t, e, "r"+strconv.Itoa(i), Config{Addr: addr}, nil)
				if d := time.Since(t0); d > worst {
					worst = d
				}
				dial := "127.0.0.1:" + strconv.Itoa(port)
				for range 3 {
					if name, err := who1589(dial); err != nil || name != "r"+strconv.Itoa(i) {
						t.Fatalf("round %d: GET = %q, %v", i, name, err)
					}
				}
				open, err := net.Dial("tcp", dial)
				if err != nil {
					t.Fatalf("round %d: dial: %v", i, err)
				}
				_, _ = io.WriteString(open, "GET /who HTTP/1.1\r\nHost: x\r\n\r\n")
				_, _ = http.ReadResponse(bufio.NewReader(open), nil)
				r.stop(t)
				_ = open.Close()
			}
			t.Logf("celeris1589 restart: engine=%v rounds=%d port=%d slowest start=%v", e, rounds, port, worst)
		})
	}
}

// TestSecondServerOnTheAddressIsRefused1589: A runs on an address, B is
// started on the same address in the same process. Every B is refused, a
// native B with ErrAddrInUse, and A keeps every new connection.
func TestSecondServerOnTheAddressIsRefused1589(t *testing.T) {
	for _, a := range allEngines1589 {
		for _, b := range allEngines1589 {
			t.Run(a.String()+"/"+b.String(), func(t *testing.T) {
				requireEngine1589(t, a)
				addr := "127.0.0.1:" + strconv.Itoa(port1589(t))
				ra := mustStart1589(t, a, "A", Config{Addr: addr}, nil)
				rb, err := start1589(t, b, "B", Config{Addr: addr}, nil)
				if rb != nil {
					rb.stop(t)
				}
				checkRefused1589(t, b, addr, err)
				// The advice: a std A (net.Listen, no SO_REUSEPORT) cannot share,
				// a native A can (its loops set SO_REUSEPORT).
				if err != nil {
					cannot := strings.Contains(err.Error(), "Config.ReusePort cannot help")
					if a == Std && !cannot {
						t.Errorf("beside std, the error should say ReusePort cannot help: %v", err)
					}
					if a != Std && cannot {
						t.Errorf("beside a native server, ReusePort would share, but the error says it cannot help: %v", err)
					}
				}
				if got := names1589(t, ra.addr, 16); got["A"] != 16 {
					t.Errorf("after the refused start, A answered %d of 16 new connections: %v", got["A"], got)
				}
			})
		}
	}
}

// TestHelperProcess1589 is the child of TestSecondServerInAnotherProcessIsRefused1589:
// it starts B as CELERIS_1589_CHILD says and prints what happened. Without
// that variable it does nothing.
func TestHelperProcess1589(t *testing.T) {
	spec := os.Getenv("CELERIS_1589_CHILD")
	if spec == "" {
		return
	}
	engName, addr, _ := strings.Cut(spec, " ")
	e := map[string]EngineType{"std": Std, "epoll": Epoll, "io_uring": IOUring, "adaptive": Adaptive}[engName]
	r, err := start1589(t, e, "child", Config{Addr: addr}, nil)
	if r != nil {
		r.stop(t)
	}
	fmt.Printf("CHILD1589 started=%t addrinuse=%t eaddrinuse=%t err=%v\n",
		err == nil, errors.Is(err, ErrAddrInUse), errors.Is(err, syscall.EADDRINUSE), err)
}

// TestSecondServerInAnotherProcessIsRefused1589: A runs in this process, B in
// a child process (this test binary, run again). B is refused.
func TestSecondServerInAnotherProcessIsRefused1589(t *testing.T) {
	for _, a := range allEngines1589 {
		for _, b := range allEngines1589 {
			t.Run(a.String()+"/"+b.String(), func(t *testing.T) {
				requireEngine1589(t, a)
				requireEngine1589(t, b)
				addr := ":" + strconv.Itoa(port1589(t))
				mustStart1589(t, a, "A", Config{Addr: addr}, nil)
				cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess1589$", "-test.count=1")
				cmd.Env = append(os.Environ(), "CELERIS_1589_CHILD="+b.String()+" "+addr)
				out, err := cmd.CombinedOutput()
				line := ""
				for l := range strings.Lines(string(out)) {
					if strings.HasPrefix(l, "CHILD1589 ") {
						line = strings.TrimSpace(l)
					}
				}
				if err != nil || line == "" {
					t.Fatalf("child: %v\n%s", err, out)
				}
				t.Logf("celeris1589 other process: A=%v B=%v %s", a, b, line)
				want := "CHILD1589 started=false addrinuse=true eaddrinuse=true "
				if !strings.HasPrefix(line, want) {
					t.Errorf("child B (%v) beside A (%v) on %s: %s; want %q...", b, a, addr, line, want)
				}
				if got := names1589(t, "127.0.0.1"+addr, 16); got["A"] != 16 {
					t.Errorf("A answered %d of 16 new connections: %v", got["A"], got)
				}
			})
		}
	}
}

// TestReusePortLetsServersShare1589: with ReusePort on both, two servers start
// on one address and both serve new connections. With it on the second only,
// the second starts beside the first (no check, the behaviour before
// celeris#1589). With it on the first only, the second is refused. std
// shares only when both set it: its listener has SO_REUSEPORT only with the
// option, where a native engine's loops always set it.
func TestReusePortLetsServersShare1589(t *testing.T) {
	for _, e := range allEngines1589 {
		t.Run(e.String(), func(t *testing.T) {
			requireEngine1589(t, e)
			for _, c := range []struct {
				name         string
				first, secnd bool
				shared       bool
			}{
				{"both", true, true, true},
				{"second-only", false, true, true},
				{"first-only", true, false, false},
			} {
				t.Run(c.name, func(t *testing.T) {
					addr := "127.0.0.1:" + strconv.Itoa(port1589(t))
					ra := mustStart1589(t, e, "A", Config{Addr: addr, ReusePort: c.first}, nil)
					if !c.shared || (e == Std && !c.first) {
						rb, err := start1589(t, e, "B", Config{Addr: addr, ReusePort: c.secnd}, nil)
						if rb != nil {
							rb.stop(t)
						}
						checkRefused1589(t, e, addr, err)
						return
					}
					rb := mustStart1589(t, e, "B", Config{Addr: addr, ReusePort: c.secnd}, nil)
					got := names1589(t, addr, 64)
					t.Logf("celeris1589 shared: engine=%v case=%s answers=%v", e, c.name, got)
					if got["A"] == 0 || got["B"] == 0 {
						t.Errorf("64 new connections were answered %v: both servers should serve", got)
					}
					rb.stop(t)
					ra.stop(t)
				})
			}
		})
	}
}

// TestConcurrentStartsInOneProcess1589: two servers of one process started at
// the same instant on one address: exactly one starts, every time (the
// process's start lock per port).
func TestConcurrentStartsInOneProcess1589(t *testing.T) {
	for _, e := range nativeEngines1589 {
		t.Run(e.String(), func(t *testing.T) {
			requireEngine1589(t, e)
			for i := range 10 {
				addr := "127.0.0.1:" + strconv.Itoa(port1589(t))
				var wg sync.WaitGroup
				var rs [2]*srv1589
				var errs [2]error
				go1 := make(chan struct{})
				for k := range 2 {
					wg.Go(func() {
						<-go1
						rs[k], errs[k] = start1589(t, e, "S"+strconv.Itoa(k), Config{Addr: addr}, nil)
					})
				}
				close(go1)
				wg.Wait()
				started := 0
				for k := range 2 {
					if rs[k] != nil {
						started++
						continue
					}
					checkRefused1589(t, e, addr, errs[k])
				}
				if started != 1 {
					t.Fatalf("round %d: %d of 2 servers started on %s, want 1 (errors %v, %v)", i, started, addr, errs[0], errs[1])
				}
				for k := range 2 {
					if rs[k] != nil {
						rs[k].stop(t)
					}
				}
			}
		})
	}
}

// TestPauseResumeWithTheCheck1589: a pause and a resume re-create the listen
// sockets beside nothing but the server's own; the check, which runs at start
// only, never refuses the resume.
func TestPauseResumeWithTheCheck1589(t *testing.T) {
	for _, e := range nativeEngines1589 {
		t.Run(e.String(), func(t *testing.T) {
			requireEngine1589(t, e)
			addr := "127.0.0.1:" + strconv.Itoa(port1589(t))
			r := mustStart1589(t, e, "A", Config{Addr: addr, DisableDeferAccept: true}, nil)
			for i := range 3 {
				if err := r.s.PauseAccept(); err != nil {
					t.Fatalf("PauseAccept #%d: %v", i, err)
				}
				if err := r.s.ResumeAccept(); err != nil {
					t.Fatalf("ResumeAccept #%d: %v", i, err)
				}
				var err error
				for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); time.Sleep(20 * time.Millisecond) {
					var name string
					if name, err = who1589(addr); err == nil && name == "A" {
						break
					}
				}
				if err != nil {
					t.Fatalf("after resume #%d: %v", i, err)
				}
			}
			if m := r.s.EngineInfo(); m != nil && m.Metrics.ErrorListenerRecreate != 0 {
				t.Errorf("ErrorListenerRecreate = %d after the resumes", m.Metrics.ErrorListenerRecreate)
			}
		})
	}
}

// reuseListen1589 is a listener with SO_REUSEPORT, the kind a socket-inheritance
// restart hands the new process while the old one (a native server with
// ReusePort set) still listens on the port.
func reuseListen1589(addr string) (net.Listener, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		err := c.Control(func(fd uintptr) {
			serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
		})
		if err != nil {
			return err
		}
		return serr
	}}
	return lc.Listen(context.Background(), "tcp", addr)
}

// TestStartWithListenerAndTheCheck1589: StartWithListener closes the listener
// it is given before the check, so the listener never trips it; sharing is on
// only when ReusePort says so. The old server of a restart still listens: the
// new one is refused without the option and serves beside it with it.
func TestStartWithListenerAndTheCheck1589(t *testing.T) {
	for _, e := range nativeEngines1589 {
		t.Run(e.String(), func(t *testing.T) {
			requireEngine1589(t, e)
			t.Run("alone", func(t *testing.T) {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				r := mustStart1589(t, e, "new", Config{}, ln)
				if got := names1589(t, ln.Addr().String(), 8); got["new"] != 8 {
					t.Errorf("answers %v", got)
				}
				r.stop(t)
			})
			for _, share := range []bool{false, true} {
				t.Run("old-still-listening/reuseport="+strconv.FormatBool(share), func(t *testing.T) {
					addr := "127.0.0.1:" + strconv.Itoa(port1589(t))
					mustStart1589(t, e, "old", Config{Addr: addr, ReusePort: true}, nil)
					ln, err := reuseListen1589(addr)
					if err != nil {
						t.Fatalf("inherited listener: %v", err)
					}
					rb, err := start1589(t, e, "new", Config{ReusePort: share}, ln)
					if !share {
						if rb != nil {
							rb.stop(t)
						}
						checkRefused1589(t, e, addr, err)
						return
					}
					if err != nil {
						t.Fatalf("with ReusePort the new server did not start beside the old one: %v", err)
					}
					got := names1589(t, addr, 64)
					t.Logf("celeris1589 restart pair: engine=%v answers=%v", e, got)
					if got["old"] == 0 || got["new"] == 0 {
						t.Errorf("answers %v: both should serve", got)
					}
				})
			}
		})
	}
}

// TestOverlappingAddresses1589: a specific address against the wildcard of its
// family, both ways, and IPv6: overlapping addresses are refused as net.Listen
// refuses them; addresses that do not overlap both start.
func TestOverlappingAddresses1589(t *testing.T) {
	if ln, err := net.Listen("tcp6", "[::1]:0"); err != nil {
		if os.Getenv("CELERIS_REQUIRE_DUALSTACK") == "1" {
			t.Fatalf("no IPv6 loopback here: %v", err)
		}
		t.Skipf("no IPv6 loopback here: %v", err)
	} else {
		_ = ln.Close()
	}
	cases := []struct {
		a, b    string // %d is the port
		refused bool
	}{
		{"127.0.0.1:%d", "0.0.0.0:%d", true},
		{"0.0.0.0:%d", "127.0.0.1:%d", true},
		{"127.0.0.1:%d", "127.0.0.2:%d", false},
		{"[::1]:%d", "[::1]:%d", true},
		{"[::]:%d", "127.0.0.1:%d", true}, // a dual-stack IPv6 wildcard covers IPv4
		{"127.0.0.1:%d", "[::]:%d", true},
		{"[::1]:%d", "127.0.0.1:%d", false},
	}
	for _, e := range allEngines1589 {
		t.Run(e.String(), func(t *testing.T) {
			requireEngine1589(t, e)
			for _, c := range cases {
				t.Run(strings.ReplaceAll(c.a+"_"+c.b, "%d", "P"), func(t *testing.T) {
					port := port1589(t)
					a, b := fmt.Sprintf(c.a, port), fmt.Sprintf(c.b, port)
					mustStart1589(t, e, "A", Config{Addr: a}, nil)
					rb, err := start1589(t, e, "B", Config{Addr: b}, nil)
					if rb != nil {
						defer rb.stop(t)
					}
					if c.refused {
						checkRefused1589(t, e, b, err)
						return
					}
					if err != nil {
						t.Fatalf("%s does not overlap %s, and B did not start: %v", b, a, err)
					}
				})
			}
		})
	}
}

// ---- from server_prebound_listener_linux_test.go ----

// TestStartWithListener_DefaultEngine is celeris#614 at the documented entry
// point: Server.StartWithListener on the DEFAULT engine, which on Linux is
// adaptive. Every adaptive cell of the nightly died here — the adaptive
// engine ignored the supplied listener, invented its own port, and the
// sub-engine constructor rejected the mismatch ("ambiguous configuration:
// Addr=... but Listener is bound to ..."), so the server never started.
//
// The config is built exactly the way the validation reference apps build it:
// Addr carries the "<host>:0" from -bind and the caller binds that itself
// before handing celeris the listener.
func TestStartWithListener_DefaultEngine(t *testing.T) {
	// nativetest binds 127.0.0.1:0, hands the listener over with
	// StartWithListenerAndContext, fails at once on a Start error, and
	// returns once the server reports its own address, which it checks is on
	// the listener's port: it must be serving on the listener's OWN address,
	// not one it picked. A /ping on the listener's address is not that
	// proof: the adaptive engine closes the listener and rebinds the port,
	// and another server can take it in between and answer (celeris#1653);
	// the helper then starts again on a fresh port.
	r := nativetest.StartContext(t, func() *Server {
		s := New(Config{Addr: "127.0.0.1:0", Workers: 2}) // no Engine: the default is adaptive on Linux
		s.GET("/ping", func(c *Context) error { return c.String(http.StatusOK, "ok") })
		return s
	})
	s := r.Server
	// One request, no retry: 60 s covers a connect the kernel completes only
	// after resending a SYN that a full conntrack table on a busy runner
	// dropped (1+2+4+8+16 s); the readiness wait it replaces retried instead.
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Get("http://" + r.Addr + "/ping")
	if err != nil {
		t.Fatalf("GET /ping on %s: %v", r.Addr, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("GET /ping = %d %q, want 200 \"ok\"", resp.StatusCode, body)
	}

	if info := s.EngineInfo(); info == nil || info.Type != Adaptive {
		t.Fatalf("engine = %v, want adaptive (the Linux default)", info)
	}

	r.Cancel()
	sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer scancel()
	_ = s.Shutdown(sctx)
	select {
	case <-r.Done():
	case <-time.After(15 * time.Second):
		t.Fatal("StartWithListenerAndContext did not return after shutdown")
	}
}

// ---- from shutdown_maxconns_1589_linux_test.go ----

// TestShutdownDrainHonoursMaxConns1589: the shutdown's drain of the accept
// queues (celeris#1589) takes a Config.MaxConns slot for every connection it
// accepts, as every other accept does. With MaxConns 2 reached by two
// kept-alive connections and six more waiting in the kernel's queue, a
// graceful Shutdown serves at most the slots that free up (never past
// MaxConns), and the limiter's count is 0 once the server has stopped: every
// slot given back at a close was taken first. (Found by the review of #1606:
// io_uring's drain accepted without a slot, served all six and left the count
// at -6.) On epoll, io_uring and adaptive.
func TestShutdownDrainHonoursMaxConns1589(t *testing.T) {
	const maxConns, queued = 2, 6
	for _, e := range nativeEngines1589 {
		t.Run(e.String(), func(t *testing.T) {
			requireEngine1589(t, e)
			addr := "127.0.0.1:" + strconv.Itoa(port1589(t))
			s := New(Config{Engine: e, Workers: 2, MaxConns: maxConns, Addr: addr, ShutdownTimeout: 10 * time.Second})
			s.GET("/x", func(c *Context) error { return c.String(http.StatusOK, "x") })
			done := make(chan error, 1)
			go func() { done <- s.Start() }()
			for dl := time.Now().Add(20 * time.Second); s.Addr() == nil; time.Sleep(2 * time.Millisecond) {
				select {
				case err := <-done:
					t.Fatalf("%v did not start: %v", e, err)
				default:
				}
				if time.Now().After(dl) {
					t.Fatalf("%v did not start", e)
				}
			}
			ep := s.engineRef.Load()
			if ep == nil {
				t.Fatal("no engine")
			}
			lp, ok := (*ep).(interface{ ConnLimiter() *limit.Limiter })
			if !ok || lp.ConnLimiter() == nil {
				t.Fatalf("%v has no connection limiter with MaxConns set", e)
			}
			lim := lp.ConnLimiter()
			type cl struct {
				c  net.Conn
				br *bufio.Reader
			}
			dial := func() cl {
				c, err := net.DialTimeout("tcp", addr, 5*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = c.Close() })
				if _, err := io.WriteString(c, "GET /x HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				return cl{c, bufio.NewReader(c)}
			}
			answered := func(x cl, d time.Duration) bool {
				_ = x.c.SetReadDeadline(time.Now().Add(d))
				resp, err := http.ReadResponse(x.br, nil)
				if err != nil {
					return false
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				return true
			}
			for i := range maxConns {
				if !answered(dial(), 5*time.Second) {
					t.Fatalf("kept-alive connection %d was not served", i)
				}
			}
			var wait []cl
			for range queued {
				wait = append(wait, dial())
			}
			for _, x := range wait {
				if answered(x, 200*time.Millisecond) {
					t.Fatal("PREMISE: a connection past MaxConns was served before the shutdown")
				}
			}
			before := lim.Count()
			sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer scancel()
			if err := s.Shutdown(sctx); err != nil {
				t.Errorf("Shutdown: %v", err)
			}
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				t.Fatal("the server did not stop")
			}
			servedPast := 0
			for _, x := range wait {
				if answered(x, 2*time.Second) {
					servedPast++
				}
			}
			after := lim.Count()
			t.Logf("celeris1589 drain under MaxConns: engine=%v max=%d queued_past_the_limit=%d served_of_them=%d limiter_count before shutdown %d, after %d", e, maxConns, queued, servedPast, before, after)
			if before != maxConns {
				t.Errorf("PREMISE: the limiter counted %d before the shutdown, want %d", before, maxConns)
			}
			if servedPast > maxConns {
				t.Errorf("%d of the %d connections queued past MaxConns=%d were served by the shutdown: more than the slots that can free up", servedPast, queued, maxConns)
			}
			if after != 0 {
				t.Errorf("the limiter's count is %d after the server stopped, want 0 (a slot given back that was never taken)", after)
			}
		})
	}
}

// ---- from shutdown_newconns_1589_linux_test.go ----

// drainLog1589 is a slog.Handler that adds up what the native engines log at
// Debug when a graceful shutdown drains a listener's accept queue before its
// close (celeris#1589): the queue's length when the drain began, the
// connections it accepted, and the connections still queued at the close,
// which the close resets ("left_at_close"). Every other record is dropped.
type drainLog1589 struct {
	queued, accepted, left atomic.Int64
}

func (d *drainLog1589) Enabled(context.Context, slog.Level) bool { return true }
func (d *drainLog1589) WithAttrs([]slog.Attr) slog.Handler       { return d }
func (d *drainLog1589) WithGroup(string) slog.Handler            { return d }
func (d *drainLog1589) Handle(_ context.Context, r slog.Record) error {
	if !strings.Contains(r.Message, "drained the listener's accept queue") {
		return nil
	}
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "queued":
			d.queued.Add(a.Value.Int64())
		case "accepted":
			d.accepted.Add(a.Value.Int64())
		case "left_at_close":
			d.left.Add(a.Value.Int64())
		}
		return true
	})
	return nil
}

// acceptQueue1589 is the number of connections in the accept queues of the
// listening sockets on local port, as the kernel lists them (/proc/net/tcp and
// tcp6, state 0A, rx_queue); -1 when neither file can be read.
func acceptQueue1589(port int) int {
	suffix := fmt.Sprintf(":%04X", port)
	n, read := 0, false
	for _, file := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, err := os.ReadFile(file)
		if err != nil {
			continue
		}
		read = true
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 5 || f[3] != "0A" || !strings.HasSuffix(f[1], suffix) {
				continue
			}
			if _, rx, ok := strings.Cut(f[4], ":"); ok {
				if v, err := strconv.ParseInt(rx, 16, 64); err == nil {
					n += int(v)
				}
			}
		}
	}
	if !read {
		return -1
	}
	return n
}

// TestShutdownServesTheQueuedConnections1589 is the strict half of the
// shutdown's drain (celeris#1589): connections fully established and sitting
// in the listener's accept queue before the shutdown starts are every one
// accepted and answered, none reset and none left unanswered, on epoll,
// io_uring and adaptive, by Server.Shutdown ("shutdown") and by a cancel of
// StartWithContext's context ("cancel").
//
// The server runs two loops (Workers: 2, the minimum; io_uring may run fewer
// where RLIMIT_MEMLOCK funds fewer rings), and requests to /hold keep each of
// them in a handler, so none accepts: connections to /hold are
// opened until both handlers are in (one that lands on a held loop waits in
// its queue and is answered like the others). The test then connects n
// clients, each of which sends its request (TCP_DEFER_ACCEPT hands a
// connection to the accept queue with its first bytes), and waits until the
// kernel lists all n in the listener's queue (a PREMISE, not a sleep). The
// shutdown begins, the handler is released, and every one of the n must be
// answered. Which path accepted them (the drain at the listener's close, or
// an ordinary accept before it) is logged, not asserted.
func TestShutdownServesTheQueuedConnections1589(t *testing.T) {
	const n = 32
	for _, e := range nativeEngines1589 {
		for _, how := range []string{"shutdown", "cancel"} {
			t.Run(how+"/"+e.String(), func(t *testing.T) {
				requireEngine1589(t, e)
				port := port1589(t)
				addr := "127.0.0.1:" + strconv.Itoa(port)
				drains := &drainLog1589{}
				s := New(Config{Engine: e, Workers: 2, Addr: addr, ShutdownTimeout: 10 * time.Second, Logger: slog.New(drains)})
				entered := make(chan struct{}, 8)
				release := make(chan struct{})
				var releaseOnce sync.Once
				let := func() { releaseOnce.Do(func() { close(release) }) }
				t.Cleanup(let)
				s.GET("/hold", func(c *Context) error {
					select {
					case entered <- struct{}{}:
					default: // a /hold served after the release
					}
					<-release
					return c.String(http.StatusOK, "held")
				})
				s.GET("/x", func(c *Context) error { return c.String(http.StatusOK, "x") })
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- s.StartWithContext(ctx) }()
				for dl := time.Now().Add(20 * time.Second); s.Addr() == nil; time.Sleep(2 * time.Millisecond) {
					select {
					case err := <-done:
						t.Fatalf("%v did not start: %v", e, err)
					default:
					}
					if time.Now().After(dl) {
						t.Fatalf("%v did not start", e)
					}
				}
				dial := func() net.Conn {
					c, err := net.DialTimeout("tcp", addr, 3*time.Second)
					if err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = c.Close() })
					_ = c.SetDeadline(time.Now().Add(20 * time.Second))
					return c
				}
				// Hold every loop the engine runs (io_uring runs as many workers as
				// RLIMIT_MEMLOCK funds, which can be one). A /hold that lands on a
				// loop already held waits in that loop's accept queue.
				loops := 2
				if p := s.EventLoopProvider(); p != nil {
					loops = p.NumWorkers()
				}
				var holds []net.Conn
				for in := 0; in < loops; {
					if len(holds) == 16 {
						t.Fatalf("PREMISE: %d connections to /hold, %d of %d handlers entered", len(holds), in, loops)
					}
					b := dial()
					if _, err := io.WriteString(b, "GET /hold HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil {
						t.Fatal(err)
					}
					holds = append(holds, b)
					select {
					case <-entered:
						in++
					case <-time.After(300 * time.Millisecond):
					}
				}
				waiting := len(holds) - loops
				conns := make([]net.Conn, n)
				for i := range conns {
					conns[i] = dial()
					if _, err := io.WriteString(conns[i], "GET /x HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
						t.Fatal(err)
					}
				}
				q := -1
				for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); time.Sleep(5 * time.Millisecond) {
					if q = acceptQueue1589(port); q >= n+waiting {
						break
					}
				}
				if q != n+waiting {
					t.Fatalf("PREMISE: the kernel lists %d connections in the listeners' accept queues, want the %d the held loops have not accepted (%d of them to /hold)", q, n+waiting, waiting)
				}
				shut := make(chan error, 1)
				if how == "shutdown" {
					go func() {
						sctx, scancel := context.WithTimeout(context.Background(), 15*time.Second)
						defer scancel()
						shut <- s.Shutdown(sctx)
					}()
				} else {
					cancel()
					shut <- nil
				}
				// Server.Shutdown runs Engine.Shutdown, which does not wait, and
				// then cancels Listen's context: by now the held loop will see
				// the cancel at its next turn, with the n still queued.
				time.Sleep(100 * time.Millisecond)
				let()
				answered, reset, eof, other := 0, 0, 0, 0
				first := ""
				for _, c := range append(conns, holds[loops:]...) {
					resp, err := http.ReadResponse(bufio.NewReader(c), nil)
					if err == nil {
						_, err = io.Copy(io.Discard, resp.Body)
						_ = resp.Body.Close()
					}
					switch {
					case err == nil && resp.StatusCode == http.StatusOK:
						answered++
					case errors.Is(err, syscall.ECONNRESET):
						reset++
					case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
						eof++
					default:
						other++
						if first == "" {
							first = fmt.Sprint(err)
						}
					}
				}
				select {
				case <-done:
				case <-time.After(20 * time.Second):
					t.Fatal("the server did not stop")
				}
				if err := <-shut; err != nil {
					t.Errorf("Shutdown: %v", err)
				}
				t.Logf("celeris1589 queued before shutdown: engine=%v how=%s queued=%d (of them to /hold: %d) answered=%d reset=%d unanswered_eof=%d other=%d first_other=%q drain_queued=%d drain_accepted=%d left_at_close=%d",
					e, how, n+waiting, waiting, answered, reset, eof, other, first, drains.queued.Load(), drains.accepted.Load(), drains.left.Load())
				if answered != n+waiting {
					t.Errorf("%d of the %d connections queued before the shutdown were answered: %d reset, %d closed unanswered, %d other (%s); want every one answered", answered, n+waiting, reset, eof, other, first)
				}
			})
		}
	}
}

// TestShutdownUnderNewConnections1589: one server, a stream of new
// connections (each sends its request at once), a graceful stop in the middle
// of it, by Server.Shutdown ("shutdown") and by a cancel of StartWithContext's
// context ("cancel").
//
// STRICT: no connection a native server accepted goes unanswered (client
// connections that failed after their handshake, minus those no process
// accepted, by the server's AcceptCount), and nothing else fails.
// REPORTED, never asserted (what the kernel decides): the connections the
// client saw established that the server never accepted (the kernel's window
// at the listener's close: a handshake still in progress, or a connection
// TCP_DEFER_ACCEPT held back), the connect(2) calls that were reset, and the
// connections the drain left queued at the close (left_at_close, from the
// engines' Debug record). std is the reference: it reports its own losses.
// Rounds: CELERIS_1589_SHUTDOWN_ROUNDS (default 10).
func TestShutdownUnderNewConnections1589(t *testing.T) {
	rounds := 10
	if v, err := strconv.Atoi(os.Getenv("CELERIS_1589_SHUTDOWN_ROUNDS")); err == nil && v > 0 {
		rounds = v
	}
	for _, e := range allEngines1589 {
		for _, how := range []string{"shutdown", "cancel"} {
			t.Run(how+"/"+e.String(), func(t *testing.T) {
				requireEngine1589(t, e)
				var served, refused, lost, other, dials, accepts, hsReset int
				var lostAt []string
				firstOther := ""
				drains := &drainLog1589{}
				for range rounds {
					addr := "127.0.0.1:" + strconv.Itoa(port1589(t))
					s := New(Config{Engine: e, Workers: 2, Addr: addr, ShutdownTimeout: 10 * time.Second, Logger: slog.New(drains)})
					s.GET("/who", func(c *Context) error { return c.String(http.StatusOK, "A") })
					ctx, cancel := context.WithCancel(context.Background())
					done := make(chan error, 1)
					go func() { done <- s.StartWithContext(ctx) }()
					for dl := time.Now().Add(20 * time.Second); s.Addr() == nil; time.Sleep(2 * time.Millisecond) {
						if time.Now().After(dl) {
							cancel()
							t.Fatalf("%v did not start", e)
						}
					}
					var mu sync.Mutex
					var term atomic64
					stop := make(chan struct{})
					var wg sync.WaitGroup
					for range 4 {
						wg.Go(func() {
							for {
								select {
								case <-stop:
									return
								default:
								}
								c, err := net.DialTimeout("tcp", addr, 2*time.Second)
								if err != nil {
									mu.Lock()
									switch {
									case errors.Is(err, syscall.ECONNREFUSED):
										refused++
									case errors.Is(err, syscall.ECONNRESET):
										// connect(2) itself was reset: the handshake was
										// in flight when the listener closed. The kernel's
										// window; the connection was never established.
										hsReset++
									default:
										other++
										if firstOther == "" {
											firstOther = err.Error()
										}
									}
									mu.Unlock()
									time.Sleep(time.Millisecond)
									continue
								}
								_ = c.SetDeadline(time.Now().Add(5 * time.Second))
								_, werr := io.WriteString(c, "GET /who HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
								resp, err := http.ReadResponse(bufio.NewReader(c), nil)
								mu.Lock()
								dials++
								if werr == nil && err == nil {
									_, _ = io.Copy(io.Discard, resp.Body)
									_ = resp.Body.Close()
									served++
								} else {
									lost++
									lostAt = append(lostAt, term.since())
								}
								mu.Unlock()
								_ = c.Close()
								time.Sleep(500 * time.Microsecond)
							}
						})
					}
					time.Sleep(200 * time.Millisecond)
					term.mark()
					if how == "shutdown" {
						sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
						_ = s.Shutdown(sctx)
						scancel()
					} else {
						cancel()
					}
					select {
					case <-done:
					case <-time.After(15 * time.Second):
						t.Fatal("the server did not stop")
					}
					time.Sleep(100 * time.Millisecond)
					close(stop)
					wg.Wait()
					cancel()
					if info := s.EngineInfo(); info != nil {
						accepts += int(info.Metrics.AcceptCount)
					}
				}
				neverAccepted, acceptedUnanswered := -1, -1
				if e != Std {
					neverAccepted = dials - accepts
					acceptedUnanswered = lost - neverAccepted
				}
				t.Logf("celeris1589 shutdown: engine=%v how=%s rounds=%d established=%d served=%d refused=%d handshake_reset=%d lost_after_handshake=%d never_accepted=%d accepted_unanswered=%d left_at_close=%d drain_accepted=%d other=%d first_other=%q lost_at=%v",
					e, how, rounds, dials, served, refused, hsReset, lost, neverAccepted, acceptedUnanswered, drains.left.Load(), drains.accepted.Load(), other, firstOther, lostAt)
				if e != Std && (acceptedUnanswered > 0 || other != 0) {
					t.Errorf("%d connections accepted and then not answered, %d other failures, across the stop; want 0", acceptedUnanswered, other)
				}
			})
		}
	}
}

// atomic64 stamps a moment and reports times relative to it, for the log.
type atomic64 struct{ t0 atomic.Int64 }

func (a *atomic64) mark() { a.t0.Store(time.Now().UnixNano()) }
func (a *atomic64) since() string {
	t0 := a.t0.Load()
	if t0 == 0 {
		return "pre"
	}
	return strconv.FormatInt((time.Now().UnixNano()-t0)/1e6, 10) + "ms"
}
