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
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// celeris#1589, the native restart without a passed descriptor: an OLD
// process serves; a NEW process starts on the same address with
// Config.ReusePort while the old one serves; both accept for a while; the old
// one shuts down gracefully. Clients open new connections and send requests
// on kept-alive ones the whole time. The test counts, per round, refused and
// reset connections and requests sent but never answered, with the time of
// each failure relative to the old process's SIGTERM. It is a measurement:
// it reports the counts and fails only when a round cannot be run at all,
// unless CELERIS_1589_RESTART_STRICT=1 makes any failure a test failure.
//
// Two arms: "main" (the old process started with the default, no ReusePort;
// only the new one sets it) and "both" (both set it).

func restartChild1589() {
	role := os.Getenv("CELERIS_RESTART_ROLE")
	say := func(format string, args ...any) {
		fmt.Printf("RESTART %s pid=%d "+format+"\n", append([]any{role, os.Getpid()}, args...)...)
	}
	e := handoffEngines1589[os.Getenv("CELERIS_RESTART_ENGINE")]
	s := New(Config{
		Engine: e, Workers: 2, Addr: os.Getenv("CELERIS_RESTART_ADDR"),
		ReusePort:       os.Getenv("CELERIS_RESTART_REUSEPORT") == "1",
		ShutdownTimeout: 10 * time.Second,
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
	say("EXITED accepts=%d requests=%d err=%v", accepts, reqs, err)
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

func TestNativeRestartWithReusePort1589(t *testing.T) {
	rounds := 20
	if v, err := strconv.Atoi(os.Getenv("CELERIS_1589_RESTART_ROUNDS")); err == nil && v > 0 {
		rounds = v
	}
	strict := os.Getenv("CELERIS_1589_RESTART_STRICT") == "1"
	cells := []string{"epoll/main", "epoll/both", "io_uring/main", "io_uring/both", "adaptive/main", "adaptive/both"}
	// CELERIS_1589_RESTART_CELLS picks cells, comma-separated; "std/both" is
	// the control: net/http's listener with SO_REUSEPORT on both processes (std
	// has no main arm: its listener has SO_REUSEPORT only with the option).
	if v := os.Getenv("CELERIS_1589_RESTART_CELLS"); v != "" {
		cells = strings.Split(v, ",")
	}
	for _, cell := range cells {
		eng, arm, _ := strings.Cut(cell, "/")
		{
			t.Run(eng+"/"+arm, func(t *testing.T) {
				if eng == "io_uring" {
					wdSkipUnlessIOUring(t)
				}
				var tot restartCounts1589
				var kinds []string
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
					exited, ok := old.wait("EXITED", 30*time.Second)
					if !ok {
						t.Errorf("round %d: the old process did not exit: %s", round, exited)
					}
					drainMs := (time.Now().UnixNano() - c.term.Load()) / 1e6
					oldExit := exited
					time.Sleep(300 * time.Millisecond)
					close(stop)
					wg.Wait()
					_ = nw.cmd.Process.Signal(syscall.SIGTERM)
					newExit, _ := nw.wait("EXITED", 30*time.Second)
					t.Logf("celeris1589 restart: engine=%s arm=%s round=%d dials=%d ok_old=%d ok_new=%d refused=%d new_reset=%d new_eof=%d ka_reset=%d ka_eof=%d other=%d ka_closed_by_server=%d old_drain_ms=%d failures=%v first_other=%q old_exit=%q new_exit=%q",
						eng, arm, round, c.dials, c.okOld, c.okNew, c.refused, c.newReset, c.newEOF, c.kaReset, c.kaEOF, c.other, c.kaClosedByServer, drainMs, c.failAt, c.firstOther, oldExit, newExit)
					tot.okOld += c.okOld
					tot.okNew += c.okNew
					tot.refused += c.refused
					tot.newReset += c.newReset
					tot.newEOF += c.newEOF
					tot.kaReset += c.kaReset
					tot.kaEOF += c.kaEOF
					tot.other += c.other
					tot.kaClosedByServer += c.kaClosedByServer
					kinds = append(kinds, c.failAt...)
				}
				sort.Strings(kinds)
				t.Logf("celeris1589 restart TOTAL: engine=%s arm=%s rounds=%d ok_old=%d ok_new=%d refused=%d new_reset=%d new_eof=%d ka_reset=%d ka_eof=%d other=%d ka_closed_by_server=%d",
					eng, arm, rounds, tot.okOld, tot.okNew, tot.refused, tot.newReset, tot.newEOF, tot.kaReset, tot.kaEOF, tot.other, tot.kaClosedByServer)
				bad := tot.refused + tot.newReset + tot.newEOF + tot.kaReset + tot.kaEOF + tot.other
				if strict && bad != 0 {
					t.Errorf("%d connections or requests failed across the restart", bad)
				}
			})
		}
	}
}
