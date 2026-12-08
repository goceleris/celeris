//go:build linux

package celeris

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// The restart hand-off of the docs (graceful-shutdown, "Zero-downtime restart
// via socket handoff"), run as the docs write it, on every engine
// (celeris#1589): the old process listens with net.Listen on its first start
// (celeris.InheritListener returned nil), keeps the listener's file to hand
// on, and serves through StartWithListenerAndContext with Config.Addr empty.
// At the restart it starts the new process with that file and
// CELERIS_LISTENER_FD in its environment; the new process takes it with
// InheritListener and starts the same way. Once the new process serves, the
// old one drains and exits. A client opens new connections the whole time.
// That works on std only. On the native engines the old process starts and
// keeps its listener's socket (celeris#1654), and the new process's start on
// the inherited socket, which keeps the order of celeris#1589, is refused with
// an error that says why and names the restart that works there
// (TestNativeRestartWithReusePort1589).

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
			// celeris#1654: on every engine the old process starts. On the native
			// engines it keeps the socket of its net.Listen listener as the first
			// loop's listen socket, so the copy it keeps to hand on (File) is the
			// same socket, not another listener.
			l0, ok := wait("HANDOFF old pid=", 30*time.Second)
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
			if name != "std" {
				// The new process takes the socket with InheritListener, whose
				// start on the native engines keeps the order of celeris#1589: it
				// closes its copy, finds the socket still listening in the old
				// process, and is refused with an error that says so and names the
				// restart that works there (TestNativeRestartWithReusePort1589). The
				// old process serves on, alone, and drains.
				if ok && strings.HasSuffix(l, "READY") {
					close(stop)
					report("new-started")
					t.Fatalf("the new process started on %s on an inherited socket the old one still listens on: %s", name, l)
				}
				for _, want := range []string{"still open elsewhere", "start the new process with Config.ReusePort", "std engine only"} {
					if !strings.Contains(l, want) {
						t.Errorf("the new process's start error does not say %q: %s", want, l)
					}
				}
				time.Sleep(300 * time.Millisecond)
				_, _ = io.WriteString(stdin, "drain\n")
				if l, ok := wait("HANDOFF old pid=", 30*time.Second); !ok || !strings.Contains(l, "EXITED") {
					t.Errorf("the old process did not drain and exit: %s", l)
				}
				close(stop)
				report("native-new-refused")
				if load.old.Load() == 0 || load.new.Load() != 0 {
					t.Errorf("answers old=%d new=%d: only the old process should have served", load.old.Load(), load.new.Load())
				}
				return
			}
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
