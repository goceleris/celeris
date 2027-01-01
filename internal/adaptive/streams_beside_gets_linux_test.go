//go:build linux

package adaptive_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/adaptive"
	"github.com/goceleris/celeris/middleware/sse"
)

// The switch up counts only the connections the switch would move. A server
// that holds many SSE streams and few GET connections must not switch to
// io_uring on the streams, which would stay on epoll, and one that holds enough
// GET connections must, with the streams left where they are and still served.
//
// The production controller runs here (the shape table included), over a real
// epoll and a real io_uring. Like the other tests that need a real io_uring,
// these skip where there is none (and fail under CELERIS_REQUIRE_UPSWITCH=1).
// The GET clients are closed loops, and each arm asserts the request rate it
// got: below 1000 a second the shape table's point is the old 24, not 12, and
// the arm would judge nothing.

const (
	sbgWorkers = 4
	// the controller ticks once a second; a held arm waits this many ticks.
	sbgHold = 10 * time.Second
)

type sbgRig struct {
	t    *testing.T
	ae   *adaptive.Engine
	addr string
}

func startSBG(t *testing.T) *sbgRig {
	t.Helper()
	requireIOUring98(t)
	s := celeris.New(celeris.Config{
		Engine:          celeris.Adaptive,
		Workers:         sbgWorkers,
		ShutdownTimeout: 3 * time.Second,
		Addr:            "127.0.0.1:0",
	})
	s.GET("/ka", func(c *celeris.Context) error { return c.String(200, "ok") })
	s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
		tick := time.NewTicker(100 * time.Millisecond)
		defer tick.Stop()
		for i := 1; ; i++ {
			select {
			case <-c.Context().Done():
				return
			case <-tick.C:
			}
			if err := c.Send(sse.Event{ID: strconv.Itoa(i), Data: "x"}); err != nil {
				return
			}
		}
	}}))
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Error("the server did not stop within 30 s")
		}
	})
	var addr net.Addr
	for range 1500 {
		select {
		case err := <-done:
			t.Fatalf("the adaptive server did not start: %v", err)
		default:
		}
		if a := s.Addr(); a != nil {
			if c, err := net.DialTimeout("tcp", a.String(), time.Second); err == nil {
				_ = c.Close()
				addr = a
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if addr == nil {
		t.Fatal("the adaptive server never answered")
	}
	ae, ok := s.EventLoopProvider().(*adaptive.Engine)
	if !ok {
		t.Fatalf("the engine is %T, want *adaptive.Engine", s.EventLoopProvider())
	}
	if got := ae.ActiveEngine().Type().String(); got != "epoll" {
		t.Fatalf("the adaptive engine started on %s; these tests start on epoll", got)
	}
	ae.FreezeSwitching()
	ae.TuneControllerForTest(0)
	return &sbgRig{t: t, ae: ae, addr: addr.String()}
}

// streams opens n SSE streams and counts the events each receives.
func (r *sbgRig) streams(n int, stop <-chan struct{}) []*atomic.Int64 {
	counts := make([]*atomic.Int64, n)
	for i := range counts {
		counts[i] = new(atomic.Int64)
		c, err := net.DialTimeout("tcp", r.addr, 3*time.Second)
		if err != nil {
			r.t.Fatalf("stream dial: %v", err)
		}
		if _, err := io.WriteString(c, "GET /events HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
			r.t.Fatalf("stream write: %v", err)
		}
		cnt := counts[i]
		go func() {
			defer func() { _ = c.Close() }()
			go func() { <-stop; _ = c.Close() }()
			br := bufio.NewReader(c)
			for {
				line, err := br.ReadString('\n')
				if err != nil {
					return
				}
				if strings.HasPrefix(line, "id:") {
					cnt.Add(1)
				}
			}
		}()
	}
	return counts
}

// gets runs n closed-loop keep-alive GET clients until stop closes.
func (r *sbgRig) gets(n int, stop <-chan struct{}) *sync.WaitGroup {
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		c, err := net.DialTimeout("tcp", r.addr, 3*time.Second)
		if err != nil {
			r.t.Fatalf("get dial: %v", err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { _ = c.Close() }()
			br := bufio.NewReader(c)
			for {
				select {
				case <-stop:
					return
				default:
				}
				_ = c.SetDeadline(time.Now().Add(5 * time.Second))
				if _, err := io.WriteString(c, "GET /ka HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					return
				}
				resp, err := http.ReadResponse(br, nil)
				if err != nil {
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()
	}
	return &wg
}

func (r *sbgRig) requests() uint64 {
	return r.ae.Metrics().RequestCount
}

// requireRate waits until the servers' requests grow by at least want a second,
// measured over a second, and fails if they never do.
func (r *sbgRig) requireRate(want float64) {
	r.t.Helper()
	for range 20 {
		a := r.requests()
		time.Sleep(time.Second)
		if got := float64(r.requests() - a); got >= want {
			return
		}
	}
	r.t.Fatalf("the GET clients never sustained %v requests a second: the shape table's point would be 24, not 12, and the arm would judge nothing", want)
}

// controllerSwitches lets the controller run for up to within and reports whether it switched.
func (r *sbgRig) controllerSwitches(within time.Duration) bool {
	r.ae.UnfreezeSwitching()
	defer r.ae.FreezeSwitching()
	for dl := time.Now().Add(within); time.Now().Before(dl); time.Sleep(50 * time.Millisecond) {
		if r.ae.ActiveEngine().Type().String() == "io_uring" {
			return true
		}
	}
	return false
}

func nonMovable(t *testing.T, ae *adaptive.Engine) int64 {
	t.Helper()
	nm, ok := ae.ActiveEngine().(interface{ NonMovableConns() int64 })
	if !ok {
		t.Fatalf("the active engine %T has no NonMovableConns", ae.ActiveEngine())
	}
	return nm.NonMovableConns()
}

// Arm A: streams at 12 a loop and GETs at 4 a loop are 16 a loop raw and 4
// movable: the server stays on epoll, with the streams counted out. Its control
// arm is the same raw count of GETs alone, which switches.
func TestStreamsBesideGETsStayOnEpoll(t *testing.T) {
	const streams, gets = sbgWorkers * 12, sbgWorkers * 4
	r := startSBG(t)
	stop := make(chan struct{})
	counts := r.streams(streams, stop)
	wg := r.gets(gets, stop)
	defer func() { close(stop); wg.Wait() }()
	r.requireRate(1000)
	for dl := time.Now().Add(5 * time.Second); nonMovable(t, r.ae) != streams && time.Now().Before(dl); time.Sleep(20 * time.Millisecond) {
	}
	if got := nonMovable(t, r.ae); got != streams {
		t.Fatalf("NonMovableConns = %d, want the %d streams", got, streams)
	}
	before, t0 := r.requests(), time.Now()
	switched := r.controllerSwitches(sbgHold)
	rate := float64(r.requests()-before) / time.Since(t0).Seconds()
	if switched {
		t.Fatalf("the server switched to io_uring on %d streams and %d GETs (%d raw a loop, %d movable a loop)",
			streams, gets, (streams+gets)/sbgWorkers, gets/sbgWorkers)
	}
	if rate < 1000 {
		t.Fatalf("the GET clients made %.0f requests a second over the hold: under 1000 the point is 24 and the arm judges nothing", rate)
	}
	for i, n := range counts {
		if n.Load() == 0 {
			t.Errorf("stream %d received no event", i)
		}
	}
}

// The control arm of A: GET connections alone at 16 a loop switch.
func TestGETsAloneAtTheSameRawCountSwitch(t *testing.T) {
	const gets = sbgWorkers * 16
	r := startSBG(t)
	stop := make(chan struct{})
	wg := r.gets(gets, stop)
	defer func() { close(stop); wg.Wait() }()
	r.requireRate(1000)
	if !r.controllerSwitches(sbgHold) {
		t.Fatalf("%d GET connections (16 a loop, all movable) did not switch within %v", gets, sbgHold)
	}
}

// Arm B: the movable count is 16 a loop beside the streams, over the 12 point:
// the server switches, the GET connections end up on io_uring, the streams stay
// on epoll and keep being served, and the count epoll holds is unchanged.
func TestStreamsBesideEnoughGETsSwitchAndAreServed(t *testing.T) {
	const streams, gets = sbgWorkers * 12, sbgWorkers * 16
	r := startSBG(t)
	epollEng := r.ae.ActiveEngine() // the handle stays valid after the switch
	stop := make(chan struct{})
	counts := r.streams(streams, stop)
	wg := r.gets(gets, stop)
	defer func() { close(stop); wg.Wait() }()
	r.requireRate(1000)
	for dl := time.Now().Add(5 * time.Second); nonMovable(t, r.ae) != streams && time.Now().Before(dl); time.Sleep(20 * time.Millisecond) {
	}
	if got := nonMovable(t, r.ae); got != streams {
		t.Fatalf("NonMovableConns = %d before the switch, want the %d streams", got, streams)
	}
	if !r.controllerSwitches(sbgHold) {
		t.Fatalf("%d GETs beside %d streams did not switch within %v", gets, streams, sbgHold)
	}
	// Streams are served on after the switch.
	before := make([]int64, len(counts))
	for i, n := range counts {
		before[i] = n.Load()
	}
	time.Sleep(2 * time.Second)
	for i, n := range counts {
		if n.Load() <= before[i] {
			t.Errorf("stream %d received nothing in the 2 s after the switch", i)
		}
	}
	if got := epollEng.(interface{ NonMovableConns() int64 }).NonMovableConns(); got != streams {
		t.Errorf("after the switch the epoll engine counts %d non-movable connections, want the %d streams (none moved, none closed)", got, streams)
	}
	// The GET connections move at their request boundaries: poll for most of them.
	var got int64
	for dl := time.Now().Add(15 * time.Second); time.Now().Before(dl); time.Sleep(100 * time.Millisecond) {
		if got = r.ae.ActiveEngine().Metrics().ActiveConnections; got >= int64(gets)*3/4 {
			return
		}
	}
	t.Errorf("io_uring holds %d connections 15 s after the switch, want most of the %d GET connections", got, gets)
}
