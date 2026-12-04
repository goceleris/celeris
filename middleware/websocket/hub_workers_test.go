package websocket

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// This file runs the Hub's broadcast scenarios with the experiment switch
// CELERIS_WS_HUB_WORKERS off (dispatch: one goroutine per Conn, semaphore) and
// on (dispatchWorkers: per-broadcast workers on a shared cursor, small hubs
// inline). The scenarios are the same for both; an assertion that holds for one
// and not the other is a behaviour difference and is called out where it is.

// hubModes are the two settings of the switch.
var hubModes = []struct {
	name string
	val  string
	on   bool
}{
	{"switch-off", "0", false},
	{"switch-on", "1", true},
}

// forHubModes runs fn once per setting of the switch. t.Setenv makes the
// subtests sequential. The Hub reads the variable in NewHub, so fn must build
// its Hub inside; hubFor does that and checks the Hub took the intended path.
func forHubModes(t *testing.T, fn func(t *testing.T, mode string)) {
	t.Helper()
	for _, m := range hubModes {
		t.Run(m.name, func(t *testing.T) {
			t.Setenv("CELERIS_WS_HUB_WORKERS", m.val)
			fn(t, m.val)
		})
	}
}

// hubFor builds a Hub and fails if its path is not the one the switch asks for,
// so a scenario cannot pass twice on the same code by accident.
func hubFor(t testing.TB, mode string, cfg HubConfig) *Hub {
	t.Helper()
	h := NewHub(cfg)
	if want := mode == "1"; h.workers != want {
		t.Fatalf("Hub.workers = %v with CELERIS_WS_HUB_WORKERS=%q, want %v", h.workers, mode, want)
	}
	return h
}

// fakeConn is a net.Conn whose Write is supplied by the test, so a scenario can
// make a Conn fast, failing, panicking, blocked or recording without sockets or
// goroutines of its own.
type fakeConn struct {
	write  func(p []byte) (int, error)
	closed chan struct{}
	once   sync.Once
}

func newFakeConn(write func(p []byte) (int, error)) *fakeConn {
	return &fakeConn{write: write, closed: make(chan struct{})}
}

func (f *fakeConn) Read([]byte) (int, error) { <-f.closed; return 0, net.ErrClosed }
func (f *fakeConn) Write(p []byte) (int, error) {
	if f.write == nil {
		return len(p), nil
	}
	return f.write(p)
}
func (f *fakeConn) Close() error                     { f.once.Do(func() { close(f.closed) }); return nil }
func (f *fakeConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (f *fakeConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (f *fakeConn) SetDeadline(time.Time) error      { return nil }
func (f *fakeConn) SetReadDeadline(time.Time) error  { return nil }
func (f *fakeConn) SetWriteDeadline(time.Time) error { return nil }
func wrapFake(f *fakeConn) *Conn {
	ctx, cancel := context.WithCancel(context.Background())
	return newConn(ctx, cancel, f, 512, 512)
}

// hubMember is a registered Conn with the fake behind it.
type hubMember struct {
	conn *Conn
	fake *fakeConn
}

func addMember(h *Hub, write func(p []byte) (int, error)) hubMember {
	f := newFakeConn(write)
	c := wrapFake(f)
	h.Register(c)
	return hubMember{conn: c, fake: f}
}

// sizes straddle hubInlineMax (8) and cover several workers.
var hubSizes = []int{1, 2, 8, 9, 40, 300}

// TestHubWorkersDeliverAll: every matching Conn gets exactly one frame and
// delivered counts them, at every size.
func TestHubWorkersDeliverAll(t *testing.T) {
	forHubModes(t, func(t *testing.T, mode string) {
		for _, n := range hubSizes {
			h := hubFor(t, mode, HubConfig{})
			var got atomic.Int64
			for range n {
				addMember(h, func(p []byte) (int, error) { got.Add(1); return len(p), nil })
			}
			delivered, err := h.Broadcast(OpText, []byte("hello"))
			if err != nil || delivered != n {
				t.Fatalf("n=%d: delivered=%d err=%v, want %d nil", n, delivered, err, n)
			}
			if int(got.Load()) != n {
				t.Fatalf("n=%d: %d writes reached the Conns, want %d", n, got.Load(), n)
			}
			h.Close()
		}
	})
}

// frames splits a stream of unmasked server text frames with payloads shorter
// than 126 bytes into payload strings, and fails the test on a torn frame.
func frames(t *testing.T, b []byte) []string {
	t.Helper()
	var out []string
	for len(b) > 0 {
		if len(b) < 2 || b[0] != 0x81 || b[1] >= 126 || len(b) < 2+int(b[1]) {
			t.Fatalf("torn or foreign frame in stream: % x", b)
		}
		n := int(b[1])
		out = append(out, string(b[2:2+n]))
		b = b[2+n:]
	}
	return out
}

// TestHubWorkersPerConnOrder: with several publishers broadcasting at once,
// every frame arrives intact at every Conn (no interleaving inside a frame) and
// each publisher's own frames arrive in the order it sent them. A publisher
// returns from a Broadcast only after every write returned, so its next frame
// cannot overtake its previous one on any Conn.
func TestHubWorkersPerConnOrder(t *testing.T) {
	const publishers, perPub = 4, 60
	forHubModes(t, func(t *testing.T, mode string) {
		for _, n := range []int{3, 9, 50} {
			h := hubFor(t, mode, HubConfig{MaxConcurrency: 4})
			type rec struct {
				mu  sync.Mutex
				buf bytes.Buffer
			}
			recs := make([]*rec, n)
			for i := range recs {
				r := &rec{}
				recs[i] = r
				addMember(h, func(p []byte) (int, error) {
					r.mu.Lock()
					r.buf.Write(p)
					r.mu.Unlock()
					return len(p), nil
				})
			}
			var wg sync.WaitGroup
			for p := range publishers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for s := range perPub {
						d, err := h.Broadcast(OpText, fmt.Appendf(nil, "p%d-%04d", p, s))
						if err != nil || d != n {
							t.Errorf("publisher %d seq %d: delivered=%d err=%v, want %d nil", p, s, d, err, n)
							return
						}
					}
				}()
			}
			wg.Wait()
			for i, r := range recs {
				r.mu.Lock()
				got := frames(t, r.buf.Bytes())
				r.mu.Unlock()
				if len(got) != publishers*perPub {
					t.Fatalf("n=%d conn %d: %d frames, want %d", n, i, len(got), publishers*perPub)
				}
				next := make([]int, publishers)
				for _, f := range got {
					var p, s int
					if _, err := fmt.Sscanf(f, "p%d-%d", &p, &s); err != nil {
						t.Fatalf("bad payload %q: %v", f, err)
					}
					if s != next[p] {
						t.Fatalf("n=%d conn %d: publisher %d frame %d arrived where %d was due", n, i, p, s, next[p])
					}
					next[p]++
				}
			}
			h.Close()
		}
	})
}

var errFakeWrite = errors.New("fake write failure")

// TestHubWorkersDeliveredAndFirstErr: delivered counts only the Conns that took
// the write, and the error is a per-Conn write error from a failing Conn.
func TestHubWorkersDeliveredAndFirstErr(t *testing.T) {
	forHubModes(t, func(t *testing.T, mode string) {
		for _, n := range hubSizes {
			bad := n / 3
			h := hubFor(t, mode, HubConfig{OnSlowConn: func(*Conn, error) HubPolicy { return HubPolicyDrop }})
			for i := range n {
				if i < bad {
					addMember(h, func([]byte) (int, error) { return 0, errFakeWrite })
				} else {
					addMember(h, nil)
				}
			}
			delivered, err := h.Broadcast(OpText, []byte("x"))
			if delivered != n-bad {
				t.Fatalf("n=%d: delivered=%d, want %d", n, delivered, n-bad)
			}
			if bad == 0 {
				if err != nil {
					t.Fatalf("n=%d: err=%v, want nil", n, err)
				}
			} else if !errors.Is(err, errFakeWrite) {
				t.Fatalf("n=%d: err=%v, want the write failure", n, err)
			}
			if h.Len() != n {
				t.Fatalf("n=%d: Drop policy changed Len to %d", n, h.Len())
			}
			h.Close()
		}
	})
}

// TestHubWorkersPolicies: OnSlowConn gets the same (Conn, error) pairs and
// drop / remove / close have the same results; removals and closes are applied
// only after the broadcast, so the callback always sees the full membership.
func TestHubWorkersPolicies(t *testing.T) {
	policies := []struct {
		name       string
		policy     HubPolicy
		inHub      bool
		wantClosed bool
	}{
		{"drop", HubPolicyDrop, true, false},
		{"remove", HubPolicyRemove, false, false},
		{"close", HubPolicyClose, false, true},
	}
	forHubModes(t, func(t *testing.T, mode string) {
		for _, pc := range policies {
			for _, n := range []int{4, 9, 60} {
				var (
					h       *Hub
					mu      sync.Mutex
					seen    = map[*Conn]error{}
					lenSeen []int
				)
				h = hubFor(t, mode, HubConfig{OnSlowConn: func(c *Conn, err error) HubPolicy {
					mu.Lock()
					seen[c] = err
					lenSeen = append(lenSeen, h.Len())
					mu.Unlock()
					return pc.policy
				}})
				var bad, good []hubMember
				for i := range n {
					if i%3 == 0 {
						bad = append(bad, addMember(h, func([]byte) (int, error) { return 0, errFakeWrite }))
					} else {
						good = append(good, addMember(h, nil))
					}
				}
				delivered, err := h.Broadcast(OpText, []byte("x"))
				if delivered != len(good) || !errors.Is(err, errFakeWrite) {
					t.Fatalf("%s n=%d: delivered=%d err=%v, want %d and the write failure", pc.name, n, delivered, err, len(good))
				}
				mu.Lock()
				if len(seen) != len(bad) {
					t.Fatalf("%s n=%d: OnSlowConn saw %d Conns, want %d", pc.name, n, len(seen), len(bad))
				}
				for _, b := range bad {
					if e, ok := seen[b.conn]; !ok || !errors.Is(e, errFakeWrite) {
						t.Fatalf("%s n=%d: OnSlowConn missed a failing Conn or got %v", pc.name, n, e)
					}
				}
				for _, l := range lenSeen {
					if l != n {
						t.Fatalf("%s n=%d: a removal was applied during the broadcast (Len %d seen in the callback)", pc.name, n, l)
					}
				}
				mu.Unlock()
				wantLen := len(good)
				if pc.inHub {
					wantLen = n
				}
				if h.Len() != wantLen {
					t.Fatalf("%s n=%d: Len=%d, want %d", pc.name, n, h.Len(), wantLen)
				}
				for _, b := range bad {
					if b.conn.closed.Load() != pc.wantClosed {
						t.Fatalf("%s n=%d: bad Conn closed=%v, want %v", pc.name, n, b.conn.closed.Load(), pc.wantClosed)
					}
				}
				for _, g := range good {
					if g.conn.closed.Load() {
						t.Fatalf("%s n=%d: a healthy Conn was closed", pc.name, n)
					}
				}
				h.Close()
			}
		}
	})
}

// TestHubWorkersPanicInWrite: a panic in a Conn's write is recovered for that
// Conn. The panic is the first error, the Conn is closed and unregistered, and
// every other Conn is still delivered to, with fewer workers than panics so a
// worker has to survive several.
func TestHubWorkersPanicInWrite(t *testing.T) {
	forHubModes(t, func(t *testing.T, mode string) {
		for _, tc := range []struct{ n, conc int }{{5, 0}, {40, 2}, {40, 1}, {200, 0}} {
			h := hubFor(t, mode, HubConfig{MaxConcurrency: tc.conc})
			var bad []hubMember
			good := 0
			for i := range tc.n {
				if i%4 == 0 {
					bad = append(bad, addMember(h, func([]byte) (int, error) { panic("write boom") }))
				} else {
					addMember(h, nil)
					good++
				}
			}
			delivered, err := h.Broadcast(OpText, []byte("x"))
			if delivered != good {
				t.Fatalf("n=%d conc=%d: delivered=%d, want %d", tc.n, tc.conc, delivered, good)
			}
			if err == nil || !strings.Contains(err.Error(), "panic in dispatch goroutine") || !strings.Contains(err.Error(), "write boom") {
				t.Fatalf("n=%d conc=%d: err=%v, want the recovered panic", tc.n, tc.conc, err)
			}
			for _, b := range bad {
				if !b.conn.closed.Load() {
					t.Fatalf("n=%d conc=%d: a panicking Conn was not closed", tc.n, tc.conc)
				}
			}
			if h.Len() != good {
				t.Fatalf("n=%d conc=%d: Len=%d, want %d", tc.n, tc.conc, h.Len(), good)
			}
			// The hub still works after the panics.
			if d, err := h.Broadcast(OpText, []byte("y")); d != good || err != nil {
				t.Fatalf("n=%d conc=%d: second broadcast delivered=%d err=%v, want %d nil", tc.n, tc.conc, d, err, good)
			}
			h.Close()
		}
	})
}

// TestHubWorkersPanicInOnSlowConn: the same for a panic in the callback.
func TestHubWorkersPanicInOnSlowConn(t *testing.T) {
	forHubModes(t, func(t *testing.T, mode string) {
		for _, tc := range []struct{ n, conc int }{{5, 0}, {40, 2}, {40, 1}, {200, 0}} {
			h := hubFor(t, mode, HubConfig{
				MaxConcurrency: tc.conc,
				OnSlowConn:     func(*Conn, error) HubPolicy { panic("callback boom") },
			})
			var bad []hubMember
			good := 0
			for i := range tc.n {
				if i%4 == 0 {
					bad = append(bad, addMember(h, func([]byte) (int, error) { return 0, errFakeWrite }))
				} else {
					addMember(h, nil)
					good++
				}
			}
			delivered, err := h.Broadcast(OpText, []byte("x"))
			if delivered != good {
				t.Fatalf("n=%d conc=%d: delivered=%d, want %d", tc.n, tc.conc, delivered, good)
			}
			if err == nil || !strings.Contains(err.Error(), "callback boom") {
				t.Fatalf("n=%d conc=%d: err=%v, want the recovered panic", tc.n, tc.conc, err)
			}
			for _, b := range bad {
				if !b.conn.closed.Load() {
					t.Fatalf("n=%d conc=%d: the Conn whose callback panicked was not closed", tc.n, tc.conc)
				}
			}
			if h.Len() != good {
				t.Fatalf("n=%d conc=%d: Len=%d, want %d", tc.n, tc.conc, h.Len(), good)
			}
			h.Close()
		}
	})
}

// TestHubWorkersFilter: pred runs once per Conn of the snapshot, never
// concurrently, and without the Hub's lock (it takes both the read and the write
// lock here, which would deadlock if dispatch held the read lock). A Conn
// registered by pred is not part of this broadcast.
func TestHubWorkersFilter(t *testing.T) {
	forHubModes(t, func(t *testing.T, mode string) {
		for _, n := range hubSizes {
			h := hubFor(t, mode, HubConfig{})
			var got atomic.Int64
			counted := func(p []byte) (int, error) { got.Add(1); return len(p), nil }
			odd := map[*Conn]bool{}
			for i := range n {
				m := addMember(h, counted)
				odd[m.conn] = i%2 == 1
			}
			var calls, running, maxRunning atomic.Int64
			registered := false
			pred := func(c *Conn) bool {
				calls.Add(1)
				r := running.Add(1)
				for {
					m := maxRunning.Load()
					if r <= m || maxRunning.CompareAndSwap(m, r) {
						break
					}
				}
				defer running.Add(-1)
				_ = h.Len()
				if !registered {
					registered = true
					addMember(h, counted)
				}
				return odd[c]
			}
			want := n / 2
			delivered, err := h.BroadcastFilter(OpText, []byte("x"), pred)
			if err != nil || delivered != want {
				t.Fatalf("n=%d: delivered=%d err=%v, want %d nil", n, delivered, err, want)
			}
			if int(calls.Load()) != n {
				t.Fatalf("n=%d: pred called %d times, want %d (the snapshot, not the late Conn)", n, calls.Load(), n)
			}
			if maxRunning.Load() != 1 {
				t.Fatalf("n=%d: pred ran %d at a time, want 1", n, maxRunning.Load())
			}
			if int(got.Load()) != want {
				t.Fatalf("n=%d: %d writes, want %d", n, got.Load(), want)
			}
			if d, err := h.BroadcastFilter(OpText, []byte("x"), func(*Conn) bool { return false }); d != 0 || err != nil {
				t.Fatalf("n=%d: no-match broadcast delivered=%d err=%v", n, d, err)
			}
			h.Close()
		}
	})
}

// gate is a write that blocks until released, and says when a write has
// arrived.
type gate struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGate() *gate { return &gate{entered: make(chan struct{}), release: make(chan struct{})} }
func (g *gate) write(p []byte) (int, error) {
	g.once.Do(func() { close(g.entered) })
	<-g.release
	return len(p), nil
}

func waitFor(t *testing.T, what string, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

// TestHubWorkersCloseDuringBroadcast: Hub.Close does not return while a
// broadcast that took its snapshot is still writing, and the broadcast finishes
// its deliveries.
func TestHubWorkersCloseDuringBroadcast(t *testing.T) {
	forHubModes(t, func(t *testing.T, mode string) {
		for _, n := range []int{3, 40} {
			h := hubFor(t, mode, HubConfig{})
			g := newGate()
			var got atomic.Int64
			addMember(h, g.write)
			for range n - 1 {
				addMember(h, func(p []byte) (int, error) { got.Add(1); return len(p), nil })
			}
			bdone := make(chan struct{})
			var delivered int
			var berr error
			go func() {
				defer close(bdone)
				delivered, berr = h.Broadcast(OpText, []byte("x"))
			}()
			waitFor(t, "the blocked write", g.entered)
			cdone := make(chan struct{})
			go func() { defer close(cdone); h.Close() }()
			select {
			case <-cdone:
				t.Fatalf("n=%d: Hub.Close returned while a broadcast was still writing", n)
			case <-time.After(150 * time.Millisecond):
			}
			close(g.release)
			waitFor(t, "the broadcast", bdone)
			waitFor(t, "Hub.Close", cdone)
			if delivered != n || berr != nil {
				t.Fatalf("n=%d: delivered=%d err=%v, want %d nil", n, delivered, berr, n)
			}
			if d, err := h.Broadcast(OpText, []byte("late")); d != 0 || err != nil {
				t.Fatalf("n=%d: broadcast on a closed Hub delivered=%d err=%v", n, d, err)
			}
		}
	})
}

// TestHubWorkersClose: Close's own fan-out closes every Conn, with the
// concurrency cap in force at several settings (Close is the same code with the
// switch on and off).
func TestHubWorkersClose(t *testing.T) {
	forHubModes(t, func(t *testing.T, mode string) {
		for _, conc := range []int{0, 1, 4, -1} {
			h := hubFor(t, mode, HubConfig{MaxConcurrency: conc})
			var ms []hubMember
			for range 100 {
				ms = append(ms, addMember(h, nil))
			}
			h.Close()
			for _, m := range ms {
				if !m.conn.closed.Load() {
					t.Fatalf("conc=%d: a Conn was left open by Hub.Close", conc)
				}
			}
			h.Close()
		}
	})
}

// concurrencyProbe is a write that counts the writes in flight. With a barrier
// of k it holds the first writes until k are in flight together (or 5 s pass),
// which shows that k writes can run at once; max is the most ever seen.
type concurrencyProbe struct {
	cur, max atomic.Int64
	barrier  int64
	open     chan struct{}
	opened   atomic.Bool
}

func newProbe(barrier int) *concurrencyProbe {
	return &concurrencyProbe{barrier: int64(barrier), open: make(chan struct{})}
}

func (p *concurrencyProbe) write(b []byte) (int, error) {
	c := p.cur.Add(1)
	for {
		m := p.max.Load()
		if c <= m || p.max.CompareAndSwap(m, c) {
			break
		}
	}
	if p.barrier > 0 {
		if c >= p.barrier && p.opened.CompareAndSwap(false, true) {
			close(p.open)
		}
		select {
		case <-p.open:
		case <-time.After(5 * time.Second):
		}
	} else {
		time.Sleep(time.Millisecond)
	}
	p.cur.Add(-1)
	return len(b), nil
}

// TestHubWorkersMaxConcurrency: the number of writes in flight at once is
// min(cap, matching Conns) and never more than the cap. cap 0 is
// DefaultHubConcurrency, negative is no cap, positive is the cap.
func TestHubWorkersMaxConcurrency(t *testing.T) {
	def := DefaultHubConcurrency()
	cases := []struct {
		name     string
		conc, n  int
		wantPeak int
	}{
		{"cap 1", 1, 40, 1},
		{"cap 3", 3, 40, 3},
		{"cap above the matching Conns", 100, 20, 20},
		{"default", 0, 2 * def, def},
		{"default, fewer Conns than the cap", 0, def - 1, def - 1},
		{"unbounded", -1, 50, 50},
	}
	forHubModes(t, func(t *testing.T, mode string) {
		for _, tc := range cases {
			if tc.n <= hubInlineMax {
				continue // GOMAXPROCS too small for this case to leave the inline range
			}
			h := hubFor(t, mode, HubConfig{MaxConcurrency: tc.conc})
			p := newProbe(tc.wantPeak)
			if tc.wantPeak == 1 {
				p = newProbe(0)
			}
			for range tc.n {
				addMember(h, p.write)
			}
			delivered, err := h.Broadcast(OpText, []byte("x"))
			if delivered != tc.n || err != nil {
				t.Fatalf("%s: delivered=%d err=%v, want %d nil", tc.name, delivered, err, tc.n)
			}
			if got := int(p.max.Load()); got != tc.wantPeak {
				t.Fatalf("%s: peak writes in flight = %d, want %d", tc.name, got, tc.wantPeak)
			}
			h.Close()
		}
	})
}

// TestHubWorkersSlowDoesNotStall: with one Conn blocked in its write, the Conns
// the cursor hands to other workers are all delivered while it is still blocked.
func TestHubWorkersSlowDoesNotStall(t *testing.T) {
	forHubModes(t, func(t *testing.T, mode string) {
		for _, conc := range []int{2, 4, 0} {
			const n = 100
			h := hubFor(t, mode, HubConfig{MaxConcurrency: conc})
			g := newGate()
			var got atomic.Int64
			allFast := make(chan struct{})
			addMember(h, g.write)
			for range n - 1 {
				addMember(h, func(p []byte) (int, error) {
					if got.Add(1) == n-1 {
						close(allFast)
					}
					return len(p), nil
				})
			}
			bdone := make(chan struct{})
			go func() { defer close(bdone); _, _ = h.Broadcast(OpText, []byte("x")) }()
			waitFor(t, "every fast Conn to be delivered while one write is blocked", allFast)
			select {
			case <-bdone:
				t.Fatalf("conc=%d: broadcast returned with a write still blocked", conc)
			default:
			}
			close(g.release)
			waitFor(t, "the broadcast", bdone)
			h.Close()
		}
	})
}

// TestHubWorkersSmallHubSlowConn records, without asserting, what a blocked
// Conn does to the others in a hub inside the inline range. With the switch on
// the caller writes them one after another, so Conns after the blocked one wait
// for it; with it off each has a goroutine. This is the one intended behaviour
// difference (see the report); the test only logs the count.
func TestHubWorkersSmallHubSlowConn(t *testing.T) {
	forHubModes(t, func(t *testing.T, mode string) {
		const n = 8
		h := hubFor(t, mode, HubConfig{})
		g := newGate()
		var got atomic.Int64
		addMember(h, g.write)
		for range n - 1 {
			addMember(h, func(p []byte) (int, error) { got.Add(1); return len(p), nil })
		}
		bdone := make(chan struct{})
		go func() { defer close(bdone); _, _ = h.Broadcast(OpText, []byte("x")) }()
		waitFor(t, "the blocked write", g.entered)
		time.Sleep(100 * time.Millisecond)
		t.Logf("mode %s: %d of %d fast Conns delivered while one write was blocked", mode, got.Load(), n-1)
		close(g.release)
		waitFor(t, "the broadcast", bdone)
		if int(got.Load()) != n-1 {
			t.Fatalf("after release: %d fast Conns delivered, want %d", got.Load(), n-1)
		}
		h.Close()
	})
}

// TestHubWorkers10000 runs 10,000 Conns through broadcasts, a filter and the
// slow-Conn policies, then Hub.Close; under -race it must neither hit the race
// detector's goroutine limit nor lose a delivery.
func TestHubWorkers10000(t *testing.T) {
	const n = 10000
	forHubModes(t, func(t *testing.T, mode string) {
		var got atomic.Int64
		h := hubFor(t, mode, HubConfig{OnSlowConn: func(*Conn, error) HubPolicy { return HubPolicyRemove }})
		ms := make([]hubMember, 0, n)
		for i := range n {
			if i%1000 == 7 {
				ms = append(ms, addMember(h, func([]byte) (int, error) { return 0, errFakeWrite }))
			} else {
				ms = append(ms, addMember(h, func(p []byte) (int, error) { got.Add(1); return len(p), nil }))
			}
		}
		delivered, err := h.Broadcast(OpText, []byte("x"))
		if delivered != n-10 || !errors.Is(err, errFakeWrite) {
			t.Fatalf("delivered=%d err=%v, want %d and the write failure", delivered, err, n-10)
		}
		if h.Len() != n-10 {
			t.Fatalf("Len=%d, want %d", h.Len(), n-10)
		}
		got.Store(0)
		delivered, err = h.Broadcast(OpText, []byte("y"))
		if delivered != n-10 || err != nil || int(got.Load()) != n-10 {
			t.Fatalf("second broadcast delivered=%d err=%v writes=%d, want %d nil", delivered, err, got.Load(), n-10)
		}
		var calls atomic.Int64
		delivered, err = h.BroadcastFilter(OpText, []byte("z"), func(*Conn) bool { return calls.Add(1)%2 == 0 })
		if delivered != (n-10)/2 || err != nil {
			t.Fatalf("filtered broadcast delivered=%d err=%v, want %d nil", delivered, err, (n-10)/2)
		}
		h.Close()
		// Close closes the Conns still registered; the ten removed by the
		// policy are not its to close.
		closed := 0
		for _, m := range ms {
			if m.conn.closed.Load() {
				closed++
			}
		}
		if closed != n-10 {
			t.Fatalf("Hub.Close left %d Conns closed, want %d", closed, n-10)
		}
		for _, m := range ms {
			_ = m.conn.Close()
		}
	})
}

// Benchmark.

func benchConnsSink(b *testing.B, h *Hub, n int) (cleanup func()) {
	b.Helper()
	cs := make([]*Conn, n)
	for i := range cs {
		cs[i] = wrapFake(newFakeConn(nil))
		h.Register(cs[i])
	}
	return func() {
		for _, c := range cs {
			_ = c.Close()
		}
	}
}

// benchConnsTCP registers n server-side Conns on real loopback TCP sockets whose
// client ends are drained by one goroutine each. It skips the benchmark if the
// sockets cannot be made (descriptor limit).
func benchConnsTCP(b *testing.B, h *Hub, n int) (cleanup func()) {
	b.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		b.Skipf("listen: %v", err)
	}
	var clients, servers []net.Conn
	closeAll := func() {
		for _, c := range clients {
			_ = c.Close()
		}
		for _, c := range servers {
			_ = c.Close()
		}
		_ = ln.Close()
	}
	for range n {
		cl, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			closeAll()
			b.Skipf("dial (descriptor limit?): %v", err)
		}
		sv, err := ln.Accept()
		if err != nil {
			_ = cl.Close()
			closeAll()
			b.Skipf("accept: %v", err)
		}
		clients = append(clients, cl)
		servers = append(servers, sv)
		go func() {
			buf := make([]byte, 64<<10)
			for {
				if _, err := cl.Read(buf); err != nil {
					return
				}
			}
		}()
		ctx, cancel := context.WithCancel(context.Background())
		h.Register(newConn(ctx, cancel, sv, 512, 4096))
	}
	return closeAll
}

// BenchmarkHubBroadcast measures one BroadcastPrepared to n registered Conns,
// with the experiment switch off and on. "sink" Conns discard the write (the
// cost is the Hub's dispatch plus Conn.WritePreparedMessage); "tcp" Conns write
// to loopback sockets (adds the syscall). The result is per broadcast; the
// delivered rate is n divided by ns/op.
func BenchmarkHubBroadcast(b *testing.B) {
	for _, kind := range []string{"sink", "tcp"} {
		for _, n := range []int{8, 128, 1024, 10000} {
			if kind == "tcp" && n > 1024 {
				continue
			}
			for _, m := range hubModes {
				b.Run(fmt.Sprintf("%s/conns=%d/%s", kind, n, m.name), func(b *testing.B) {
					b.Setenv("CELERIS_WS_HUB_WORKERS", m.val)
					h := hubFor(b, m.val, HubConfig{})
					var cleanup func()
					if kind == "sink" {
						cleanup = benchConnsSink(b, h, n)
					} else {
						cleanup = benchConnsTCP(b, h, n)
					}
					defer cleanup()
					pm, err := NewPreparedMessage(OpText, []byte(`{"seq":1,"msg":"payload of about forty bytes"}`))
					if err != nil {
						b.Fatal(err)
					}
					b.ReportAllocs()
					b.ResetTimer()
					for b.Loop() {
						if d, _ := h.BroadcastPrepared(pm); d != n {
							b.Fatalf("delivered %d, want %d", d, n)
						}
					}
					b.StopTimer()
					b.ReportMetric(float64(n)*float64(b.N)/b.Elapsed().Seconds(), "deliveries/s")
				})
			}
		}
	}
}
