package websocket

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeWire is a net.Conn that only ever sees writes: each one is handed to
// the write func. Reads block until Close, then return io.EOF.
type fakeWire struct {
	write     func(p []byte) (int, error)
	closeOnce sync.Once
	closed    chan struct{}
}

func (f *fakeWire) Write(p []byte) (int, error) { return f.write(p) }
func (f *fakeWire) Read([]byte) (int, error)    { <-f.closed; return 0, io.EOF }
func (f *fakeWire) Close() error {
	f.closeOnce.Do(func() { close(f.closed) })
	return nil
}
func (f *fakeWire) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (f *fakeWire) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (f *fakeWire) SetDeadline(time.Time) error      { return nil }
func (f *fakeWire) SetReadDeadline(time.Time) error  { return nil }
func (f *fakeWire) SetWriteDeadline(time.Time) error { return nil }

// fakeConn returns a *Conn whose wire writes go to write.
func fakeConn(write func(p []byte) error) *Conn {
	ctx, cancel := context.WithCancel(context.Background())
	return newConn(ctx, cancel, &fakeWire{
		closed: make(chan struct{}),
		write: func(p []byte) (int, error) {
			if err := write(p); err != nil {
				return 0, err
			}
			return len(p), nil
		},
	}, 256, 256)
}

// discardConn returns a *Conn whose writes succeed at once.
func discardConn() *Conn { return fakeConn(func([]byte) error { return nil }) }

// hubDispatchSizes are the matching-Conn counts the dispatch tests run at:
// one, the largest "small hub", both sides of hubWorkersMin and a hub several
// times larger than it.
func hubDispatchSizes() []int {
	return []int{1, 8, 9, hubWorkersMin - 1, hubWorkersMin, 3 * hubWorkersMin}
}

// hubSizeName names a size with the dispatch form it takes.
func hubSizeName(n int) string {
	if n >= hubWorkersMin {
		return fmt.Sprintf("workers/n=%d", n)
	}
	return fmt.Sprintf("perconn/n=%d", n)
}

var errBoom = errors.New("boom")

// TestHubDispatchPolicies runs the three OnSlowConn policies, and the default
// (nil OnSlowConn, HubPolicyClose), with one failing Conn among n, at every
// size and so in both dispatch forms.
func TestHubDispatchPolicies(t *testing.T) {
	cases := []struct {
		name        string
		policy      *HubPolicy // nil: no OnSlowConn
		expectInHub bool
		expectClose bool
	}{
		{"default close", nil, false, true},
		{"drop", ptr(HubPolicyDrop), true, false},
		{"remove", ptr(HubPolicyRemove), false, false},
		{"close", ptr(HubPolicyClose), false, true},
	}
	for _, n := range hubDispatchSizes() {
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%s/%s", hubSizeName(n), tc.name), func(t *testing.T) {
				var calls atomic.Int32
				var cfg HubConfig
				bad := fakeConn(func([]byte) error { return errBoom })
				if tc.policy != nil {
					cfg.OnSlowConn = func(c *Conn, err error) HubPolicy {
						calls.Add(1)
						if c != bad || !errors.Is(err, errBoom) {
							t.Errorf("OnSlowConn(%p, %v), want the failing Conn and errBoom", c, err)
						}
						return *tc.policy
					}
				}
				h := NewHub(cfg)
				defer h.Close()
				h.Register(bad)
				for range n - 1 {
					h.Register(discardConn())
				}

				delivered, err := h.Broadcast(OpBinary, []byte("x"))
				if !errors.Is(err, errBoom) {
					t.Errorf("err = %v, want errBoom", err)
				}
				if delivered != n-1 {
					t.Errorf("delivered = %d, want %d", delivered, n-1)
				}
				if tc.policy != nil && calls.Load() != 1 {
					t.Errorf("OnSlowConn called %d times, want 1", calls.Load())
				}
				wantLen := n
				if !tc.expectInHub {
					wantLen = n - 1
				}
				if h.Len() != wantLen {
					t.Errorf("Len = %d, want %d", h.Len(), wantLen)
				}
				if got := bad.closed.Load(); got != tc.expectClose {
					t.Errorf("failing Conn closed = %v, want %v", got, tc.expectClose)
				}
			})
		}
	}
}

func ptr[T any](v T) *T { return &v }

// TestHubDispatchPanics checks that a panic in the write and a panic in
// OnSlowConn each cost only the Conn they came from: every other Conn is
// still written, the panic is the first error, and the panicking Conns are
// closed and unregistered. Two workers over many Conns also prove a worker
// carries on after the panic. It runs at every size and with the default and
// a two-write MaxConcurrency.
func TestHubDispatchPanics(t *testing.T) {
	for _, n := range hubDispatchSizes() {
		if n < 3 {
			continue
		}
		for _, maxConc := range []int{0, 2} {
			for _, where := range []string{"write", "OnSlowConn"} {
				t.Run(fmt.Sprintf("%s/max=%d/%s", hubSizeName(n), maxConc, where), func(t *testing.T) {
					cfg := HubConfig{MaxConcurrency: maxConc}
					if where == "OnSlowConn" {
						cfg.OnSlowConn = func(*Conn, error) HubPolicy { panic("boom from OnSlowConn") }
					}
					h := NewHub(cfg)
					defer h.Close()
					bad := map[int]*Conn{}
					for i := range n {
						switch i {
						case 0, n / 2, n - 1:
							var c *Conn
							if where == "write" {
								c = fakeConn(func([]byte) error { panic("boom from write") })
							} else {
								c = fakeConn(func([]byte) error { return errBoom })
							}
							bad[i] = c
							h.Register(c)
						default:
							h.Register(discardConn())
						}
					}

					delivered, err := h.Broadcast(OpBinary, []byte("x"))
					if err == nil || !strings.Contains(err.Error(), "panic in dispatch goroutine") {
						t.Errorf("err = %v, want a recovered panic", err)
					}
					if delivered != n-len(bad) {
						t.Errorf("delivered = %d, want %d", delivered, n-len(bad))
					}
					if h.Len() != n-len(bad) {
						t.Errorf("Len = %d, want %d", h.Len(), n-len(bad))
					}
					for i, c := range bad {
						if !c.closed.Load() {
							t.Errorf("panicking Conn %d not closed", i)
						}
					}
					// The Hub is still usable.
					if _, err := h.Broadcast(OpBinary, []byte("y")); err != nil {
						t.Errorf("second broadcast: %v", err)
					}
				})
			}
		}
	}
}

// blockingConn is a Conn whose first write blocks until release is closed.
type blockingConn struct {
	*Conn
	entered chan struct{} // closed when the write starts
	release chan struct{}
}

func newBlockingConn() *blockingConn {
	b := &blockingConn{entered: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	b.Conn = fakeConn(func([]byte) error {
		once.Do(func() { close(b.entered) })
		<-b.release
		return nil
	})
	return b
}

// TestHubDispatchSlowConnDoesNotGate shows that, at every size and in both
// forms, a Conn whose write blocks does not delay the writes to the other
// Conns: all of them complete while the slow one is still blocked, and the
// broadcast returns only when the slow write does. At hub sizes of 8 or
// fewer the Conns are not written one after another on the caller: that is
// the property the goroutine-per-Conn form had and the worker form keeps.
func TestHubDispatchSlowConnDoesNotGate(t *testing.T) {
	for _, n := range hubDispatchSizes() {
		if n < 2 {
			continue
		}
		for _, maxConc := range []int{0, 2} {
			t.Run(fmt.Sprintf("%s/max=%d", hubSizeName(n), maxConc), func(t *testing.T) {
				h := NewHub(HubConfig{MaxConcurrency: maxConc})
				defer h.Close()
				slow := newBlockingConn()
				h.Register(slow.Conn)
				var fast atomic.Int64
				for range n - 1 {
					h.Register(fakeConn(func([]byte) error { fast.Add(1); return nil }))
				}

				type result struct {
					delivered int
					err       error
				}
				done := make(chan result, 1)
				go func() {
					d, err := h.Broadcast(OpBinary, []byte("x"))
					done <- result{d, err}
				}()

				deadline := time.After(10 * time.Second)
				for fast.Load() != int64(n-1) {
					select {
					case <-deadline:
						close(slow.release)
						t.Fatalf("only %d of %d fast Conns written while one write blocks", fast.Load(), n-1)
					default:
						runtime.Gosched()
					}
				}
				select {
				case <-slow.entered:
				case <-deadline:
					t.Fatal("blocked write never started")
				}
				select {
				case r := <-done:
					t.Fatalf("broadcast returned (%d, %v) while a write was still blocked", r.delivered, r.err)
				default:
				}
				close(slow.release)
				r := <-done
				if r.err != nil || r.delivered != n {
					t.Errorf("broadcast = (%d, %v), want (%d, nil)", r.delivered, r.err, n)
				}
			})
		}
	}
}

// TestHubDispatchConcurrency checks that MaxConcurrency keeps its meaning at
// every size: exactly min(MaxConcurrency, n) writes run at once (a barrier
// holds the first writes until that many have arrived, so fewer would
// deadlock the test), never more, and a negative value runs every write at
// once.
func TestHubDispatchConcurrency(t *testing.T) {
	for _, n := range hubDispatchSizes() {
		for _, maxConc := range []int{0, 1, 3, -1} {
			t.Run(fmt.Sprintf("%s/max=%d", hubSizeName(n), maxConc), func(t *testing.T) {
				want := maxConc
				switch {
				case maxConc == 0:
					want = DefaultHubConcurrency()
				case maxConc < 0:
					want = n
				}
				want = min(want, n)

				h := NewHub(HubConfig{MaxConcurrency: maxConc})
				defer h.Close()
				var (
					inflight, peak, arrived atomic.Int64
					gate                    = make(chan struct{})
					once                    sync.Once
				)
				for range n {
					h.Register(fakeConn(func([]byte) error {
						cur := inflight.Add(1)
						defer inflight.Add(-1)
						for {
							p := peak.Load()
							if cur <= p || peak.CompareAndSwap(p, cur) {
								break
							}
						}
						if arrived.Add(1) <= int64(want) {
							if arrived.Load() == int64(want) {
								once.Do(func() { close(gate) })
							}
							select {
							case <-gate:
							case <-time.After(10 * time.Second):
								return errors.New("barrier timeout: fewer writes in flight than MaxConcurrency")
							}
						}
						return nil
					}))
				}
				delivered, err := h.Broadcast(OpBinary, []byte("x"))
				if err != nil || delivered != n {
					t.Fatalf("broadcast = (%d, %v), want (%d, nil)", delivered, err, n)
				}
				if got := peak.Load(); got != int64(want) {
					t.Errorf("peak writes in flight = %d, want %d", got, want)
				}
			})
		}
	}
}

// TestHubDispatchCloseDuringBroadcast starts Hub.Close while a broadcast is
// blocked in a write: Close must not return before the broadcast does, the
// broadcast still delivers to every Conn, and afterwards every Conn is closed
// and further broadcasts reach nobody.
func TestHubDispatchCloseDuringBroadcast(t *testing.T) {
	for _, n := range hubDispatchSizes() {
		t.Run(hubSizeName(n), func(t *testing.T) {
			h := NewHub(HubConfig{})
			slow := newBlockingConn()
			conns := []*Conn{slow.Conn}
			h.Register(slow.Conn)
			for range n - 1 {
				c := discardConn()
				conns = append(conns, c)
				h.Register(c)
			}

			bdone := make(chan int, 1)
			go func() {
				d, _ := h.Broadcast(OpBinary, []byte("x"))
				bdone <- d
			}()
			<-slow.entered

			cdone := make(chan struct{})
			go func() { h.Close(); close(cdone) }()
			select {
			case <-cdone:
				t.Fatal("Close returned while a broadcast write was in flight")
			case <-time.After(50 * time.Millisecond):
			}
			close(slow.release)
			select {
			case d := <-bdone:
				if d != n {
					t.Errorf("delivered = %d, want %d", d, n)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("broadcast did not return")
			}
			select {
			case <-cdone:
			case <-time.After(10 * time.Second):
				t.Fatal("Close did not return")
			}
			for i, c := range conns {
				if !c.closed.Load() {
					t.Errorf("Conn %d not closed by Hub.Close", i)
				}
			}
			if d, err := h.Broadcast(OpBinary, []byte("y")); d != 0 || err != nil {
				t.Errorf("broadcast after Close = (%d, %v), want (0, nil)", d, err)
			}
		})
	}
}

// TestHubDispatchPerConnOrdering has two publishers broadcast numbered frames
// concurrently. Each Conn must receive whole frames, and the frames of each
// publisher in the order that publisher sent them (a publisher's next
// broadcast starts only after the previous one returned). It runs at a size
// per dispatch form.
func TestHubDispatchPerConnOrdering(t *testing.T) {
	const (
		publishers = 2
		rounds     = 40
		payload    = 8 // frame: 2 header bytes + payload
	)
	for _, n := range []int{hubWorkersMin - 1, 2 * hubWorkersMin} {
		t.Run(hubSizeName(n), func(t *testing.T) {
			type wire struct {
				mu  sync.Mutex
				buf bytes.Buffer
			}
			wires := make([]*wire, n)
			h := NewHub(HubConfig{})
			defer h.Close()
			for i := range wires {
				w := &wire{}
				wires[i] = w
				h.Register(fakeConn(func(p []byte) error {
					w.mu.Lock()
					w.buf.Write(p)
					w.mu.Unlock()
					return nil
				}))
			}

			var wg sync.WaitGroup
			for pub := range publishers {
				wg.Add(1)
				go func() {
					defer wg.Done()
					for seq := range rounds {
						var data [payload]byte
						binary.BigEndian.PutUint32(data[0:], uint32(pub))
						binary.BigEndian.PutUint32(data[4:], uint32(seq))
						d, err := h.Broadcast(OpBinary, data[:])
						if err != nil || d != n {
							t.Errorf("publisher %d round %d: (%d, %v), want (%d, nil)", pub, seq, d, err, n)
							return
						}
					}
				}()
			}
			wg.Wait()

			for i, w := range wires {
				b := w.buf.Bytes()
				if len(b) != publishers*rounds*(2+payload) {
					t.Fatalf("Conn %d received %d bytes, want %d", i, len(b), publishers*rounds*(2+payload))
				}
				next := make([]uint32, publishers)
				for len(b) > 0 {
					if b[0] != 0x82 || b[1] != payload {
						t.Fatalf("Conn %d: torn frame header % x", i, b[:2])
					}
					pub := binary.BigEndian.Uint32(b[2:])
					seq := binary.BigEndian.Uint32(b[6:])
					if pub >= publishers || seq != next[pub] {
						t.Fatalf("Conn %d: publisher %d frame %d out of order, want %d", i, pub, seq, next[pub])
					}
					next[pub]++
					b = b[2+payload:]
				}
			}
		})
	}
}

// TestHubBroadcastFilterPredSerial checks that pred is called once per Conn,
// never concurrently, and that only the matching Conns are written, at sizes
// on both sides of hubWorkersMin.
func TestHubBroadcastFilterPredSerial(t *testing.T) {
	for _, n := range []int{20, hubWorkersMin / 2, 4 * hubWorkersMin} {
		t.Run(fmt.Sprintf("n=%d", n), func(t *testing.T) {
			h := NewHub(HubConfig{})
			defer h.Close()
			var written atomic.Int64
			wantEven := 0
			even := map[*Conn]bool{}
			for i := range n {
				c := fakeConn(func([]byte) error { written.Add(1); return nil })
				even[c] = i%2 == 0
				if i%2 == 0 {
					wantEven++
				}
				h.Register(c)
			}
			var in, calls atomic.Int64
			d, err := h.BroadcastFilter(OpBinary, []byte("x"), func(c *Conn) bool {
				if in.Add(1) != 1 {
					t.Error("pred called concurrently")
				}
				calls.Add(1)
				in.Add(-1)
				return even[c]
			})
			if err != nil || d != wantEven || int(written.Load()) != wantEven {
				t.Errorf("BroadcastFilter = (%d, %v), written %d, want %d", d, err, written.Load(), wantEven)
			}
			if int(calls.Load()) != n {
				t.Errorf("pred called %d times, want %d", calls.Load(), n)
			}
		})
	}
}

// TestHubBroadcast10kConns broadcasts to 10,000 Conns twice (all, then a
// filtered half), checking every Conn is written exactly once per broadcast,
// that the writes in flight stay within MaxConcurrency, and that Close then
// closes every Conn. Run it with -race.
func TestHubBroadcast10kConns(t *testing.T) {
	const n = 10_000
	h := NewHub(HubConfig{})
	var inflight, peak atomic.Int64
	counts := make([]atomic.Int32, n)
	conns := make([]*Conn, n)
	for i := range n {
		conns[i] = fakeConn(func([]byte) error {
			cur := inflight.Add(1)
			for {
				p := peak.Load()
				if cur <= p || peak.CompareAndSwap(p, cur) {
					break
				}
			}
			counts[i].Add(1)
			inflight.Add(-1)
			return nil
		})
		h.Register(conns[i])
	}
	if d, err := h.Broadcast(OpBinary, []byte("all")); err != nil || d != n {
		t.Fatalf("Broadcast = (%d, %v), want (%d, nil)", d, err, n)
	}
	for i := range counts {
		if got := counts[i].Load(); got != 1 {
			t.Fatalf("Conn %d written %d times, want 1", i, got)
		}
	}
	index := make(map[*Conn]int, n)
	for i, c := range conns {
		index[c] = i
	}
	if d, err := h.BroadcastFilter(OpBinary, []byte("half"), func(c *Conn) bool { return index[c]%2 == 0 }); err != nil || d != n/2 {
		t.Fatalf("BroadcastFilter = (%d, %v), want (%d, nil)", d, err, n/2)
	}
	for i := range counts {
		want := int32(1)
		if i%2 == 0 {
			want = 2
		}
		if got := counts[i].Load(); got != want {
			t.Fatalf("Conn %d written %d times, want %d", i, got, want)
		}
	}
	if p, w := peak.Load(), int64(DefaultHubConcurrency()); p > w {
		t.Errorf("peak writes in flight = %d, above MaxConcurrency %d", p, w)
	}
	h.Close()
	for i, c := range conns {
		if !c.closed.Load() {
			t.Fatalf("Conn %d not closed by Hub.Close", i)
		}
	}
}

// TestHubDispatchGoexit checks that runtime.Goexit in a Conn's write or in
// OnSlowConn (t.FailNow or t.Fatal called from a fake Conn or a callback)
// costs only the Conn it came from, in both dispatch forms: Broadcast
// returns to its caller, every other Conn is written, and the policies other
// Conns' failures returned are applied. With MaxConcurrency 1 the sole worker
// is the one that exits, so the Conns after the bad one are written only if
// the broadcast carries on after it.
func TestHubDispatchGoexit(t *testing.T) {
	for _, where := range []string{"OnSlowConn", "write"} {
		for _, n := range []int{100, 300} {
			for _, maxConc := range []int{1, 0} {
				t.Run(fmt.Sprintf("%s/n=%d/max=%d", where, n, maxConc), func(t *testing.T) {
					var fast atomic.Int64
					var removeMe *Conn
					h := NewHub(HubConfig{
						MaxConcurrency: maxConc,
						OnSlowConn: func(c *Conn, _ error) HubPolicy {
							if c == removeMe {
								return HubPolicyRemove
							}
							runtime.Goexit()
							return HubPolicyDrop
						},
					})
					defer h.Close()
					// Every 50th Conn is bad: Goexit in its write, or a failed
					// write whose OnSlowConn calls Goexit. Conn 25 fails
					// plainly and is removed, to check the policies are applied.
					bad := 0
					for i := range n {
						switch {
						case i%50 == 0:
							bad++
							if where == "write" {
								h.Register(fakeConn(func([]byte) error { runtime.Goexit(); return nil }))
							} else {
								h.Register(fakeConn(func([]byte) error { return errBoom }))
							}
						case i == 25:
							removeMe = fakeConn(func([]byte) error { return errBoom })
							h.Register(removeMe)
						default:
							h.Register(fakeConn(func([]byte) error { fast.Add(1); return nil }))
						}
					}
					good := n - bad - 1

					type result struct {
						returned  bool
						delivered int
					}
					done := make(chan result, 1)
					go func() {
						var r result
						// Runs on a normal return and when Goexit ends this
						// goroutine inside Broadcast.
						defer func() { done <- r }()
						d, _ := h.Broadcast(OpBinary, []byte("x"))
						r = result{true, d}
					}()
					var r result
					select {
					case r = <-done:
					case <-time.After(10 * time.Second):
						t.Fatal("Broadcast hung")
					}
					if !r.returned {
						t.Fatalf("Broadcast did not return: its caller was ended by Goexit (fast written %d of %d, Len %d)", fast.Load(), good, h.Len())
					}
					if r.delivered != good || fast.Load() != int64(good) {
						t.Errorf("delivered %d, fast written %d, want %d", r.delivered, fast.Load(), good)
					}
					if h.Len() != n-1 {
						t.Errorf("Len = %d, want %d (the removal of the failing Conn applied)", h.Len(), n-1)
					}
				})
			}
		}
	}
}
