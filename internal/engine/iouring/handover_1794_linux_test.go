//go:build linux

package iouring

import (
	"net"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/capweight"
	"github.com/goceleris/celeris/internal/deferlinger"
)

// celeris#1794: the pause of a hand-over (BeginHandOver, the adaptive switch's
// pause of the engine it leaves) steers new connections away from a listener
// before it empties its queue and closes it, also where there is nothing to
// linger for (DisableDeferAccept). x is the outgoing engine, y the incoming
// one, both on one port, as in the close gate's tests.

// setGrace1794 sets the hand-over's wait for one test.
func setGrace1794(t *testing.T, d time.Duration) {
	t.Helper()
	old := deferlinger.SetHandOverGrace(d)
	t.Cleanup(func() { deferlinger.SetHandOverGrace(old) })
}

// pair1794 starts x and y on one port, both listening.
func pair1794(t *testing.T, disableDefer bool) (addr string, x, y *eng98, nx, ny int) {
	t.Helper()
	addr = pickAddr98(t)
	x = startOn98(t, addr, disableDefer)
	y = startOn98(t, addr, disableDefer)
	nx, ny = len(workers662(x.e)), len(workers662(y.e))
	if !getOK98(addr) {
		t.Fatal("premise: the port does not answer")
	}
	return addr, x, y, nx, ny
}

// gone1794 waits for x to have no listener left.
func gone1794(t *testing.T, x *eng98, d time.Duration) {
	t.Helper()
	if !eventually98(d, func() bool { return x.e.ListenerCount() == 0 }) {
		t.Fatalf("the outgoing engine still has %d listeners after %v", x.e.ListenerCount(), d)
	}
}

// nothingLeft1794 stops both engines and checks that no listener or
// descriptor of theirs is left and the port is free.
func nothingLeft1794(t *testing.T, addr string, x, y *eng98, fds0 int) {
	t.Helper()
	x.stop(t)
	y.stop(t)
	if !eventually98(3*time.Second, func() bool { return openFDs98(t) <= fds0 }) {
		t.Errorf("descriptors %d after both engines ended, %d before", openFDs98(t), fds0)
	}
	if n := listenersOn98(t, addr); n != 0 {
		t.Errorf("LISTEN sockets on the port after both engines ended = %d", n)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		t.Errorf("the port is not free after both engines ended: %v", err)
		return
	}
	_ = ln.Close()
}

// TestHandOverWaitsBeforeItCloses1794: a hand-over of a listener with nothing to
// linger for does not close it at once: its members weigh nothing from the
// start, it keeps accepting for the wait, and then closes, leaving no
// listener or descriptor.
func TestHandOverWaitsBeforeItCloses1794(t *testing.T) {
	const grace = 600 * time.Millisecond
	setGrace1794(t, grace)
	fds0 := openFDs98(t)
	addr, x, y, nx, ny := pair1794(t, true)
	x.e.SetCloseGate(y.e.LacksListener)
	start := time.Now()
	x.e.BeginHandOver()
	time.Sleep(grace / 2)
	if got := x.e.ListenerCount(); got != nx {
		t.Errorf("%v into the hand-over the outgoing engine has %d listeners, want %d", time.Since(start), got, nx)
	}
	if nx >= 2 {
		gi, ok := capweight.Info(addr)
		if !ok || gi.Paused != nx || gi.Program != capweight.ProgramWeighted {
			t.Errorf("during the wait the group is %+v (modelled %v), want %d paused members and the program of the pause", gi, ok, nx)
		}
	}
	for range 20 {
		if !getOK98(addr) {
			t.Error("a connection was not served during the wait")
			break
		}
	}
	gone1794(t, x, 5*time.Second)
	if d := time.Since(start); d < grace-50*time.Millisecond {
		t.Errorf("the outgoing engine closed %v after the hand-over, want at least %v", d, grace)
	}
	if got := x.e.CloseGateExtensions(); got != 0 {
		t.Errorf("extensions = %d, want 0: the incoming engine listened", got)
	}
	// The count of listeners drops before the close (io_uring cancels its accept
	// and drains first), so the kernel's table is given a moment.
	if !eventually98(time.Second, func() bool { return listenersOn98(t, addr) == ny }) {
		t.Errorf("LISTEN sockets on the port = %d, want %d (the incoming engine's)", listenersOn98(t, addr), ny)
	}
	if !getOK98(addr) {
		t.Error("the port does not answer once the incoming engine listens alone")
	}
	nothingLeft1794(t, addr, x, y, fds0)
}

// TestPauseClosesAtOnceBesideAHandOver1794: a PauseAccept closes a listener
// with nothing to linger for at once, as documented, also when it lands while a
// hand-over is waiting; a resume during the wait keeps the listener.
func TestPauseClosesAtOnceBesideAHandOver1794(t *testing.T) {
	const grace = 3 * time.Second
	for _, c := range []struct {
		name     string
		handOver bool
	}{{"PauseAccept", false}, {"PauseAcceptDuringAHandOversWait", true}} {
		t.Run(c.name, func(t *testing.T) {
			setGrace1794(t, grace)
			fds0 := openFDs98(t)
			addr, x, y, nx, _ := pair1794(t, true)
			if c.handOver {
				x.e.BeginHandOver()
				time.Sleep(100 * time.Millisecond)
				if got := x.e.ListenerCount(); got != nx {
					t.Fatalf("premise: the hand-over is not waiting: %d listeners, want %d", got, nx)
				}
			}
			start := time.Now()
			if err := x.e.PauseAccept(); err != nil {
				t.Fatalf("PauseAccept: %v", err)
			}
			if d := time.Since(start); d > time.Second {
				t.Errorf("PauseAccept took %v, want at once", d)
			}
			if got := x.e.ListenerCount(); got != 0 {
				t.Errorf("after PauseAccept returned the engine has %d listeners", got)
			}
			nothingLeft1794(t, addr, x, y, fds0)
		})
	}
	t.Run("ResumeDuringAHandOversWait", func(t *testing.T) {
		const short = 300 * time.Millisecond
		setGrace1794(t, short)
		fds0 := openFDs98(t)
		addr, x, y, nx, _ := pair1794(t, true)
		x.e.BeginHandOver()
		time.Sleep(short / 3)
		if err := x.e.ResumeAccept(); err != nil {
			t.Fatalf("ResumeAccept: %v", err)
		}
		time.Sleep(2 * short)
		if got := x.e.ListenerCount(); got != nx {
			t.Errorf("after a resume during the wait the engine has %d listeners, want %d", got, nx)
		}
		if nx >= 2 {
			if gi, ok := capweight.Info(addr); !ok || gi.Paused != 0 {
				t.Errorf("after a resume during the wait the group is %+v (modelled %v), want no paused member", gi, ok)
			}
		}
		if !getOK98(addr) {
			t.Error("the port does not answer")
		}
		nothingLeft1794(t, addr, x, y, fds0)
	})
}

// TestShutdownDuringAHandOverWait1794: a shutdown closes a waiting listener at
// once, as ever.
func TestShutdownDuringAHandOverWait1794(t *testing.T) {
	setGrace1794(t, 3*time.Second)
	fds0 := openFDs98(t)
	addr, x, y, nx, _ := pair1794(t, true)
	x.e.BeginHandOver()
	time.Sleep(100 * time.Millisecond)
	if got := x.e.ListenerCount(); got != nx {
		t.Fatalf("premise: the hand-over is not waiting: %d listeners, want %d", got, nx)
	}
	start := time.Now()
	x.cancel()
	select {
	case <-x.exited:
	case <-time.After(10 * time.Second):
		t.Fatal("the outgoing engine did not stop within 10s of its shutdown")
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("Listen returned %v after the cancel", d)
	}
	if got := x.e.ListenerCount(); got != 0 {
		t.Errorf("outgoing listeners after its shutdown = %d", got)
	}
	nothingLeft1794(t, addr, x, y, fds0)
}

// held1794 sets the engines of the hold tests: fast listen retries and gate
// checks, a short linger, and the given hand-over wait.
func held1794(t *testing.T, grace time.Duration) {
	t.Helper()
	oldBase, oldMax, oldRe := listenRetryBase, listenRetryMax, holdRecheck
	listenRetryBase, listenRetryMax, holdRecheck = 40*time.Millisecond, 80*time.Millisecond, 20*time.Millisecond
	t.Cleanup(func() { listenRetryBase, listenRetryMax, holdRecheck = oldBase, oldMax, oldRe })
	setGrace1794(t, grace)
}

// joined1794 waits until y has a listener and returns when it saw that: from
// then on the gate is open and y takes connections.
func joined1794(t *testing.T, y *eng98) time.Time {
	t.Helper()
	for dl := time.Now().Add(5 * time.Second); time.Now().Before(dl); time.Sleep(time.Millisecond) {
		if y.e.ListenerCount() > 0 {
			return time.Now()
		}
	}
	t.Fatal("the incoming engine never listened")
	return time.Time{}
}

// TestHeldListenerWaitsOnceMoreAfterTheGateOpens1794: a listener the gate held
// open (the incoming engine had none) closes one hand-over wait after the
// incoming engine listens, not at its next check; a PauseAccept or a shutdown
// during that wait ends it at once. With and without a linger.
func TestHeldListenerWaitsOnceMoreAfterTheGateOpens1794(t *testing.T) {
	for _, c := range []struct {
		name         string
		disableDefer bool
	}{{"NoLinger", true}, {"Linger", false}} {
		for _, end := range []string{"wait", "PauseAccept", "shutdown"} {
			t.Run(c.name+"/"+end, func(t *testing.T) {
				grace := 700 * time.Millisecond
				if end != "wait" {
					grace = 3 * time.Second
				}
				held1794(t, grace)
				old := deferlinger.SetLinger(150 * time.Millisecond)
				t.Cleanup(func() { deferlinger.SetLinger(old) })
				fds0 := openFDs98(t)
				addr, x, y, nx, _ := pair1794(t, c.disableDefer)
				fail := switchState98(t, x, y)
				// The NoLinger wait comes first, then the gate.
				if !eventually98(grace+3*time.Second, func() bool { return x.e.CloseGateExtensions() > 0 }) {
					t.Fatal("premise: the outgoing engine never held its listeners")
				}
				if !getOK98(addr) {
					t.Error("the port does not answer while the outgoing engine holds its listeners")
				}
				fail.Store(false)
				joined := joined1794(t, y)
				switch end {
				case "wait":
					for dl := time.Now().Add(5 * time.Second); x.e.ListenerCount() != 0; time.Sleep(5 * time.Millisecond) {
						if time.Now().After(dl) {
							t.Fatalf("the outgoing engine still has %d listeners", x.e.ListenerCount())
						}
						if !getOK98(addr) {
							t.Fatal("a connection was not served while the listeners changed hands")
						}
					}
					// The wait began when the outgoing loop next asked the gate,
					// after the incoming engine's first listener.
					if d, want := time.Since(joined), grace-100*time.Millisecond; d < want {
						t.Errorf("the outgoing engine closed %v after the incoming one listened, want at least %v", d, want)
					}
				default:
					time.Sleep(200 * time.Millisecond)
					if got := x.e.ListenerCount(); got != nx {
						t.Fatalf("premise: no wait after the gate opened: %d listeners, want %d", got, nx)
					}
					start := time.Now()
					if end == "PauseAccept" {
						if err := x.e.PauseAccept(); err != nil {
							t.Fatalf("PauseAccept: %v", err)
						}
					} else {
						x.cancel()
						select {
						case <-x.exited:
						case <-time.After(10 * time.Second):
							t.Fatal("the outgoing engine did not stop within 10s of its shutdown")
						}
					}
					if d := time.Since(start); d > time.Second {
						t.Errorf("%s took %v, want at once", end, d)
					}
					if got := x.e.ListenerCount(); got != 0 {
						t.Errorf("outgoing listeners after the %s = %d", end, got)
					}
				}
				nothingLeft1794(t, addr, x, y, fds0)
			})
		}
	}
}

// TestGateOpeningInTheFirstWaitStillOwesAWait1794: an incoming engine that had
// no listener when the hand-over began, and listens before the outgoing loop
// first asks the gate, still gets one more wait: it is its join that steers, and
// a loop that asks just after it was never held.
func TestGateOpeningInTheFirstWaitStillOwesAWait1794(t *testing.T) {
	for _, c := range []struct {
		name         string
		disableDefer bool
	}{{"NoLinger", true}, {"Linger", false}} {
		t.Run(c.name, func(t *testing.T) {
			// Long enough that the incoming engine listens well inside the
			// first wait: a loop with no listener retries within a second.
			const wait = 2400 * time.Millisecond
			held1794(t, wait)
			old := deferlinger.SetLinger(wait)
			t.Cleanup(func() { deferlinger.SetLinger(old) })
			fds0 := openFDs98(t)
			addr, x, y, _, _ := pair1794(t, c.disableDefer)
			fail := switchState98(t, x, y)
			start := time.Now()
			fail.Store(false)
			if d := joined1794(t, y).Sub(start); d > wait*3/4 {
				t.Fatalf("premise: the incoming engine took %v to listen, more than three quarters of the first wait", d)
			}
			gone1794(t, x, 10*time.Second)
			if d := time.Since(start); d < wait*7/4 {
				t.Errorf("the outgoing engine closed %v after the hand-over began, want the first wait and one more (%v)", d, 2*wait)
			}
			if got := x.e.CloseGateExtensions(); got != 0 {
				t.Errorf("extensions = %d, want 0: the incoming engine listened at the first check", got)
			}
			nothingLeft1794(t, addr, x, y, fds0)
		})
	}
}
