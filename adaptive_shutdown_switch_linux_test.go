//go:build linux

package celeris

import (
	"bufio"
	"context"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/adaptive"
)

// A Shutdown that arrives while an adaptive engine switch holds the engine's
// lock (a lazy standby's build and bind wait can hold it for seconds) must
// still mark every HTTP/1 response written from then on with exactly one
// "Connection: close", as the Server.Shutdown godoc promises for every native
// engine. It used to raise the sub-engines' flags only once it had that lock:
// every response written while the switch held it went out keep-alive. The
// switch must also not go on to make its incoming engine the running one, and
// the server must end within the shutdown's budget with its port free.
//
// The switch is held open (adaptive.SetSwitchHoldHook) in both directions,
// epoll to io_uring and io_uring to epoll, at two points:
//
//   - commit: the incoming engine is built (or found in its slot) and
//     published, not yet resumed or committed;
//   - build: a lazy standby has been built by its factory and is not recorded
//     or listening yet, so the Shutdown reaches it before its Listen starts;
//   - resumed: the incoming engine has been resumed and is about to be
//     committed. A switch held there commits once released (the Shutdown met it
//     past the point where it gives itself up); what is asserted is that every
//     response says close, the switch then lets the Shutdown stop both engines
//     at once, and the port is free. Which engine is active is not asserted.
//
// to-epoll/commit switches to io_uring first and holds the switch back (the
// epoll engine it started on is in its slot); to-epoll/build starts on io_uring
// (WorkloadHighConcurrency) so that the switch builds an epoll standby. Needs
// io_uring (skipped without it; a skip is not a pass).
func TestAdaptiveShutdownDuringSwitchSaysClose(t *testing.T) {
	wdSkipUnlessIOUring(t)
	for _, dir := range []string{"to-iouring", "to-epoll"} {
		for _, stage := range []string{adaptive.SwitchHoldCommit, adaptive.SwitchHoldBuild, adaptive.SwitchHoldResumed} {
			for _, async := range []bool{false, true} {
				name := dir + "/" + stage + "/" + map[bool]string{false: "sync", true: "async"}[async]
				t.Run(name, func(t *testing.T) { runShutdownDuringSwitch(t, dir == "to-epoll", stage, async) })
			}
		}
	}
}

// ashHead reads one response head and its Content-Length body, and returns
// the status line, the Connection header values, and an error.
func ashHead(br *bufio.Reader) (status string, conn []string, err error) {
	cl := 0
	for i := 0; ; i++ {
		l, rerr := br.ReadString('\n')
		if rerr != nil {
			return status, conn, rerr
		}
		l = strings.TrimRight(l, "\r\n")
		if l == "" {
			break
		}
		if i == 0 {
			status = l
			continue
		}
		k, v, _ := strings.Cut(l, ":")
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "connection":
			conn = append(conn, strings.TrimSpace(v))
		case "content-length":
			cl, _ = strconv.Atoi(strings.TrimSpace(v))
		}
	}
	_, err = io.CopyN(io.Discard, br, int64(cl))
	return status, conn, err
}

func runShutdownDuringSwitch(t *testing.T, toEpoll bool, stage string, async bool) {
	const budget = 10 * time.Second
	cfg := Config{Engine: Adaptive, Workers: 2, Addr: "127.0.0.1:0", AsyncHandlers: async}
	startOnIOUring := toEpoll && stage == adaptive.SwitchHoldBuild
	if startOnIOUring {
		cfg.WorkloadHint = WorkloadHighConcurrency
	}
	s := New(cfg)
	s.GET("/x", func(c *Context) error { return c.String(200, "ok") })
	startCtx, startCancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	startErr := make(chan error, 1)
	go func() {
		defer close(started)
		startErr <- s.StartWithContext(startCtx)
	}()
	t.Cleanup(func() {
		startCancel()
		select {
		case <-started:
		case <-time.After(30 * time.Second):
			t.Error("the server did not stop")
		}
	})
	var addr string
	for dl := time.Now().Add(15 * time.Second); addr == ""; {
		if time.Now().After(dl) {
			t.Fatal("the server did not start")
		}
		select {
		case err := <-startErr:
			t.Fatalf("start: %v", err)
		default:
		}
		if a := s.Addr(); a != nil {
			if c, err := net.DialTimeout("tcp", a.String(), time.Second); err == nil {
				_ = c.Close()
				addr = a.String()
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	ae, ok := (*s.engineRef.Load()).(*adaptive.Engine)
	if !ok {
		t.Fatalf("the engine is %T, want *adaptive.Engine", *s.engineRef.Load())
	}
	if startOnIOUring {
		if got := ae.ActiveEngine().Type().String(); got != IOUring.String() {
			t.Skipf("not exercised: the server started on %s, not io_uring", got)
		}
	}
	if toEpoll && !startOnIOUring {
		before := ae.ActiveEngine().Type()
		ae.ForceSwitch()
		if ae.ActiveEngine().Type() == before {
			t.Skipf("not exercised: the first switch left %v active", before)
		}
		// Past the outgoing engine's linger (about 1.5 s): connections dialled
		// below land on the engine now active.
		time.Sleep(2 * time.Second)
	}
	before := ae.ActiveEngine().Type()

	// Idle keep-alive connections, each answered once before the shutdown,
	// keep-alive (the control).
	type kc struct {
		c  net.Conn
		br *bufio.Reader
	}
	var idles []kc
	for range 6 {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		br := bufio.NewReader(c)
		if _, err := io.WriteString(c, "GET /x HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Fatal(err)
		}
		st, ch, err := ashHead(br)
		if err != nil || !strings.Contains(st, " 200 ") || len(ch) != 0 {
			t.Fatalf("control: %q Connection %q %v", st, ch, err)
		}
		idles = append(idles, kc{c, br})
	}

	// Hold the next switch open at the stage, with the engine's lock held.
	held := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	restore := adaptive.SetSwitchHoldHook(func(at string) {
		if at != stage {
			return
		}
		first := false
		once.Do(func() { first = true })
		if !first {
			return
		}
		close(held)
		<-release
	})
	t.Cleanup(restore)
	releaseOnce := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseOnce)
	switched := make(chan struct{})
	go func() {
		defer close(switched)
		ae.ForceSwitch()
	}()
	select {
	case <-held:
	case <-switched:
		t.Skipf("not exercised: the switch ended before its %s point", stage)
	case <-time.After(15 * time.Second):
		t.Fatalf("not exercised: the switch never reached its %s point", stage)
	}

	shutDone := make(chan error, 1)
	var shutElapsed time.Duration
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), budget)
		defer cancel()
		t0 := time.Now()
		err := s.Shutdown(ctx)
		shutElapsed = time.Since(t0)
		shutDone <- err
	}()
	// Shutdown has begun (it waits behind the switch for the engine's lock).
	time.Sleep(100 * time.Millisecond)

	check := func(what string, c net.Conn, br *bufio.Reader) {
		t.Helper()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(c, "GET /x HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			t.Errorf("%s: write: %v", what, err)
			return
		}
		st, ch, err := ashHead(br)
		switch {
		case err != nil:
			t.Errorf("%s: no whole response while the switch holds the lock: %q %v", what, st, err)
		case !strings.Contains(st, " 200 "):
			t.Errorf("%s: status %q", what, st)
		case len(ch) != 1 || !strings.EqualFold(ch[0], "close"):
			t.Errorf("%s: a response written after Shutdown began says Connection %q, want exactly one \"close\"", what, ch)
		}
	}
	for i, k := range idles {
		check("idle keep-alive conn "+strconv.Itoa(i), k.c, k.br)
	}
	// New connections, which either engine may accept.
	for i := range 6 {
		c, err := net.DialTimeout("tcp", addr, time.Second)
		if err != nil {
			t.Errorf("new conn %d: dial while the switch holds the lock: %v", i, err)
			continue
		}
		t.Cleanup(func() { _ = c.Close() })
		check("new conn "+strconv.Itoa(i), c, bufio.NewReader(c))
	}

	releaseOnce()
	select {
	case <-switched:
	case <-time.After(15 * time.Second):
		t.Fatal("the switch did not end once released")
	}
	select {
	case err := <-shutDone:
		if err != nil {
			t.Errorf("Shutdown: %v", err)
		}
		if shutElapsed >= budget {
			t.Errorf("Shutdown took %v, its budget is %v", shutElapsed, budget)
		}
	case <-time.After(budget + 5*time.Second):
		t.Fatalf("Shutdown did not return within its budget (%v) and 5 s", budget)
	}
	select {
	case err := <-startErr:
		if err != nil {
			t.Errorf("Start returned %v after Shutdown", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Start did not return within 5 s of Shutdown")
	}
	if got := ae.ActiveEngine().Type(); stage != adaptive.SwitchHoldResumed && got != before {
		t.Errorf("the switch that Shutdown met went on: %v is active, want %v (the switch ends without making its incoming engine the running one)", got, before)
	}
	// The port is free: nothing of either engine still holds it.
	var lerr error
	for dl := time.Now().Add(2 * time.Second); time.Now().Before(dl); time.Sleep(20 * time.Millisecond) {
		var ln net.Listener
		if ln, lerr = net.Listen("tcp", addr); lerr == nil {
			_ = ln.Close()
			break
		}
	}
	if lerr != nil {
		t.Errorf("the port %s is still held after Start returned: %v", addr, lerr)
	}
}
