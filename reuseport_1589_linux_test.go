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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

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
