//go:build linux

package celeris

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/portcheck"
)

// celeris#1654: on the native engines StartWithListener keeps the socket of a
// listener the caller made as the first loop's listen socket. The port has a
// listener at every moment of the hand-over, nothing queued on the listener is
// lost, and a copy of the socket held by another process is served.

// load1654 opens new connections to addr until stop, one GET /who with
// Connection: close each, and counts what became of them.
type load1654 struct {
	ours, other, refused, lost atomic.Int64
	firstErr                   atomic.Value
	wg                         sync.WaitGroup
	stop                       chan struct{}
}

func startLoad1654(addr, name string, workers int) *load1654 {
	l := &load1654{stop: make(chan struct{})}
	for range workers {
		l.wg.Go(func() {
			for {
				select {
				case <-l.stop:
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
				_ = c.SetDeadline(time.Now().Add(10 * time.Second))
				_, _ = io.WriteString(c, "GET /who HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
				resp, err := http.ReadResponse(bufio.NewReader(c), nil)
				switch {
				case err != nil:
					l.lost.Add(1) // connected, no answer: reset or EOF
					l.firstErr.CompareAndSwap(nil, err.Error())
				default:
					b, _ := io.ReadAll(resp.Body)
					_ = resp.Body.Close()
					if string(b) == name {
						l.ours.Add(1)
					} else {
						l.other.Add(1)
						l.firstErr.CompareAndSwap(nil, "answer "+strconv.Quote(string(b)))
					}
				}
				_ = c.Close()
				time.Sleep(time.Millisecond)
			}
		})
	}
	return l
}

func (l *load1654) end() string {
	close(l.stop)
	l.wg.Wait()
	fe, _ := l.firstErr.Load().(string)
	return fmt.Sprintf("ours=%d other=%d refused=%d lost=%d first_err=%q", l.ours.Load(), l.other.Load(), l.refused.Load(), l.lost.Load(), fe)
}

// TestPortZeroBinderChild1654 is the other process of
// TestHandOverIsNeverRefusedBesideAPortZeroPicker1654. Without
// CELERIS_1654_BINDER it does nothing. It does what a test that picks a port
// does (net.Listen on port 0, Close, then net.Listen on the port it was
// given), about once a millisecond, until its stdin closes, and reports how
// often.
func TestPortZeroBinderChild1654(t *testing.T) {
	if os.Getenv("CELERIS_1654_BINDER") != "1" {
		return
	}
	var stop atomic.Bool
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); stop.Store(true) }()
	tries, bound := 0, 0
	for !stop.Load() {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			continue
		}
		port := ln.Addr().(*net.TCPAddr).Port
		_ = ln.Close()
		tries++
		if again, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(port)); err == nil {
			bound++
			_ = again.Close()
		}
		// Paced: the other test binaries of a CI step pick ports too, and a
		// binder that spun would take theirs.
		time.Sleep(time.Millisecond)
	}
	fmt.Printf("BINDER1654 tries=%d bound=%d\n", tries, bound)
}

func startBinder1654(t *testing.T) func() string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestPortZeroBinderChild1654$", "-test.count=1")
	cmd.Env = append(os.Environ(), "CELERIS_1654_BINDER=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var once sync.Once
	var report string
	stop := func() string {
		once.Do(func() {
			_ = stdin.Close()
			_ = cmd.Wait()
			for _, l := range strings.Split(out.String(), "\n") {
				if strings.HasPrefix(l, "BINDER1654 ") {
					report = l
				}
			}
		})
		return report
	}
	t.Cleanup(func() { stop() })
	return stop
}

// TestHandOverIsNeverRefusedBesideAPortZeroPicker1654: the hand-over, again
// and again, while another process keeps picking ports with net.Listen on
// port 0 and binding them (the shape of celeris#1654's Coverage failure) and
// a client keeps opening connections to the handed listener from before the
// start to after it. No start is refused, and every connection is answered by
// the server that was handed the listener: none refused, none reset.
func TestHandOverIsNeverRefusedBesideAPortZeroPicker1654(t *testing.T) {
	const rounds = 8
	for _, e := range nativeEngines1589 {
		t.Run(e.String(), func(t *testing.T) {
			requireEngine1589(t, e)
			binder := startBinder1654(t)
			var total load1654
			for i := range rounds {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				name := "k" + strconv.Itoa(i)
				l := startLoad1654(ln.Addr().String(), name, 4)
				time.Sleep(20 * time.Millisecond) // connections queue on ln before the start
				r, err := start1589(t, e, name, Config{}, ln)
				if err != nil {
					l.end()
					t.Fatalf("round %d: the start on the handed listener was refused: %v", i, err)
				}
				time.Sleep(100 * time.Millisecond)
				res := l.end()
				r.stop(t)
				t.Logf("celeris1654 handover engine=%v round=%d %s", e, i, res)
				total.ours.Add(l.ours.Load())
				total.other.Add(l.other.Load())
				total.refused.Add(l.refused.Load())
				total.lost.Add(l.lost.Load())
				if l.ours.Load() == 0 || l.other.Load() != 0 || l.refused.Load() != 0 || l.lost.Load() != 0 {
					t.Errorf("round %d: %s; want every connection answered by %s", i, res, name)
				}
			}
			t.Logf("celeris1654 handover engine=%v rounds=%d ours=%d other=%d refused=%d lost=%d %s",
				e, rounds, total.ours.Load(), total.other.Load(), total.refused.Load(), total.lost.Load(), binder())
		})
	}
}

// holdCopy1654 starts a process that holds a copy of ln's socket and never
// accepts on it (the shape of systemd socket activation), until the test ends.
func holdCopy1654(t *testing.T, ln net.Listener) {
	t.Helper()
	f, err := ln.(*net.TCPListener).File()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sleep", "120")
	cmd.ExtraFiles = []*os.File{f}
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		t.Fatalf("start a process to hold a copy of the listener: %v", err)
	}
	_ = f.Close()
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
}

// TestHandedSocketWithAnIdleCopyIsServed1654: a listener whose socket another
// process also holds, idle, is served by the native engines, every connection
// by this server; before celeris#1654 the start was refused with ErrAddrInUse.
// Both on 127.0.0.1 and on the dual-stack wildcard net.Listen makes of ":0"
// ([::], IPV6_V6ONLY off), dialled over IPv4 and, where the host has it, IPv6.
func TestHandedSocketWithAnIdleCopyIsServed1654(t *testing.T) {
	v6 := false
	if l6, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		v6 = true
		_ = l6.Close()
	}
	for _, e := range nativeEngines1589 {
		t.Run(e.String(), func(t *testing.T) {
			requireEngine1589(t, e)
			for _, spec := range []string{"127.0.0.1:0", ":0"} {
				ln, err := net.Listen("tcp", spec)
				if err != nil {
					t.Fatal(err)
				}
				port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
				holdCopy1654(t, ln)
				r := mustStart1589(t, e, "kept", Config{}, ln)
				dials := []string{"127.0.0.1:" + port}
				if spec == ":0" && v6 {
					dials = append(dials, "[::1]:"+port)
				}
				for _, addr := range dials {
					if got := names1589(t, addr, 32); got["kept"] != 32 {
						t.Errorf("listen %q, dial %s: answers %v; want all 32 from the server that was handed the listener", spec, addr, got)
					}
				}
				t.Logf("celeris1654 idle copy engine=%v listen=%q served on %v", e, spec, dials)
				r.stop(t)
			}
		})
	}
}

// TestKeptSocketAcrossPauseAndResume1654: the kept socket is loop 0's listen
// socket and leaves at a pause as every loop's does (drained, then closed); a
// resume binds new ones. Under new connections the server serves again after
// each resume. The pause refuses and may reset connections as before
// celeris#1654; the counts are reported, not judged.
func TestKeptSocketAcrossPauseAndResume1654(t *testing.T) {
	for _, e := range nativeEngines1589 {
		t.Run(e.String(), func(t *testing.T) {
			requireEngine1589(t, e)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := ln.Addr().String()
			// Without TCP_DEFER_ACCEPT a pause drains and closes at once
			// instead of lingering 1.5 s (as TestPauseResumeWithTheCheck1589).
			r := mustStart1589(t, e, "kept", Config{DisableDeferAccept: true}, ln)
			l := startLoad1654(addr, "kept", 4)
			for i := range 3 {
				time.Sleep(50 * time.Millisecond)
				if err := r.s.PauseAccept(); err != nil {
					l.end()
					t.Fatalf("PauseAccept #%d: %v", i, err)
				}
				if err := r.s.ResumeAccept(); err != nil {
					l.end()
					t.Fatalf("ResumeAccept #%d: %v", i, err)
				}
			}
			time.Sleep(100 * time.Millisecond)
			res := l.end()
			t.Logf("celeris1654 pause-resume engine=%v %s", e, res)
			// While paused the port has no listener of this server, as before
			// celeris#1654, and another test binary may take it: other answers
			// in that window are reported, not judged.
			if l.ours.Load() == 0 {
				t.Errorf("%s; want answers from the server", res)
			}
			if got := names1589(t, addr, 16); got["kept"] != 16 {
				t.Errorf("after the resumes: answers %v", got)
			}
			if m := r.s.EngineInfo(); m != nil && m.Metrics.ErrorListenerRecreate != 0 {
				t.Errorf("ErrorListenerRecreate = %d after the resumes", m.Metrics.ErrorListenerRecreate)
			}
			r.stop(t)
		})
	}
}

// TestKeepRefusedTakesTheClosePath1654 forces Keep's trial bind to fail, as on
// a kernel that refuses a socket beside the handed one (celeris#1654 (iv)):
// the start takes the close-then-bind path with the check of celeris#1589,
// as before. A listener nobody else holds starts and serves; one whose socket
// another process holds is refused with ErrAddrInUse, the error naming the
// copy. Only that refusal reads /proc (celeris#1654 (d)).
func TestKeepRefusedTakesTheClosePath1654(t *testing.T) {
	restore := portcheck.SetKeepTrialHookForTest(func() error { return syscall.EADDRINUSE })
	t.Cleanup(restore)
	for _, e := range nativeEngines1589 {
		t.Run(e.String(), func(t *testing.T) {
			requireEngine1589(t, e)

			t.Run("alone-starts", func(t *testing.T) {
				// The close path has the port gap of before celeris#1654: another
				// test binary can take the port in it and refuse the start. Such a
				// refusal is retried, up to three tries, each on a new port.
				var (
					r     *srv1589
					addr  string
					logs  lockedLog1654
					reads int64
				)
				for try := 1; ; try++ {
					ln, err := net.Listen("tcp", "127.0.0.1:0")
					if err != nil {
						t.Fatal(err)
					}
					addr = ln.Addr().String()
					reads = portcheck.HandedOverReads()
					r, err = start1589(t, e, "closed", Config{Logger: slog.New(slog.NewTextHandler(&logs, nil))}, ln)
					if err == nil {
						break
					}
					if !errors.Is(err, ErrAddrInUse) || try == 3 {
						t.Fatalf("try %d: the start on the close path: %v", try, err)
					}
					t.Logf("try %d: the close path's start was refused (port taken in its gap): %v", try, err)
				}
				if !strings.Contains(logs.String(), "closing supplied listener") {
					t.Errorf("the start did not take the close-then-bind path; log:\n%s", logs.String())
				}
				if n := portcheck.HandedOverReads() - reads; n != 0 {
					t.Errorf("a start that was not refused read /proc %d times; want 0", n)
				}
				if got := names1589(t, addr, 16); got["closed"] != 16 {
					t.Errorf("answers %v", got)
				}
				r.stop(t)
			})

			t.Run("idle-copy-is-refused", func(t *testing.T) {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				holdCopy1654(t, ln)
				addr := ln.Addr().String()
				reads := portcheck.HandedOverReads()
				rb, err := start1589(t, e, "closed", Config{}, ln)
				if rb != nil {
					rb.stop(t)
				}
				checkRefused1589(t, e, addr, err)
				if err != nil && !strings.Contains(err.Error(), "still open elsewhere") {
					t.Errorf("the refusal does not name the copy: %v", err)
				}
				if n := portcheck.HandedOverReads() - reads; n != 1 {
					t.Errorf("the refused start read /proc %d times; want 1", n)
				}
			})
		})
	}
}

// TestKeptListenerAlreadySharingIsNotKept1654: a listener that already has
// SO_REUSEPORT may have other sockets beside it, so it is not kept: it is
// closed and the address checked, as before celeris#1654, and a server already
// listening there refuses the start. (A listener bound elsewhere than the
// address it reports is not kept either:
// TestInheritedListenerSharesTheAddress1589/another-address-is-refused.)
func TestKeptListenerAlreadySharingIsNotKept1654(t *testing.T) {
	for _, e := range nativeEngines1589 {
		t.Run(e.String(), func(t *testing.T) {
			requireEngine1589(t, e)
			addr := "127.0.0.1:" + strconv.Itoa(port1589(t))
			mustStart1589(t, e, "old", Config{Addr: addr, ReusePort: true}, nil)
			ln, err := reuseListen1589(addr)
			if err != nil {
				t.Fatal(err)
			}
			rb, err := start1589(t, e, "new", Config{}, ln)
			if rb != nil {
				rb.stop(t)
			}
			checkRefused1589(t, e, addr, err)
		})
	}
}

type lockedLog1654 struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedLog1654) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog1654) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
