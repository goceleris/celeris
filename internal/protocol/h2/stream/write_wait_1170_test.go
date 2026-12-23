package stream

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris/internal/mono"
)

// celeris#1170: a pool handler's wait for window is a record in the stall books,
// judged by the rule of every stalled stream, by the handler's own timer.

// waitRig1170 is a manager with a short write window (real timers) and a pool
// stream whose send window is shut.
func waitRig1170(t *testing.T, wt time.Duration, initWin uint32) (*Manager, *Stream) {
	t.Helper()
	_, m, _ := wdSetup889(t)
	m.SetWriteTimeout(wt)
	m.initWin.Store(initWin)
	s := openStream893(t, m, 1)
	s.flags.Or(flagAsyncRunning)
	s.SetWindowSize(0)
	return m, s
}

// run1170 waits for window as a pool handler with rest bytes to send and reports
// the error and how long it took.
func run1170(s *Stream, w *SendWait, rest int) (time.Duration, error) {
	t0 := time.Now()
	err := s.AwaitSendWindowRate(w, rest)
	return time.Since(t0), err
}

const wait1170 = 40 * time.Millisecond

// waitHeld1170 is the bytes the waiters of m still have to send.
func waitHeld1170(m *Manager) int64 {
	m.stallMu.Lock()
	defer m.stallMu.Unlock()
	return m.waitHeldLocked()
}

// Nothing is granted: the wait is judged at the end of its window, like a
// buffered tail. With no bytes in flight that is the first window; with a 1 MiB
// window the seed covers four more (the bounds of TestWriteUnreadStreamBounds889).
func TestWaiterNothingGrantedIsResetAtTheBound1170(t *testing.T) {
	for _, tc := range []struct {
		initWin uint32
		windows int
	}{{0, 1}, {65535, 1}, {1 << 20, 5}} {
		m, s := waitRig1170(t, wait1170, tc.initWin)
		var w SendWait
		took, err := run1170(s, &w, 4<<20)
		w.End(s, s.Gen())
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("initWin %d: err %v, want os.ErrDeadlineExceeded", tc.initWin, err)
		}
		if lo, hi := time.Duration(tc.windows-1)*wait1170+wait1170/2, time.Duration(tc.windows)*wait1170+500*time.Millisecond; took < lo || took > hi {
			t.Fatalf("initWin %d: reset after %v, want about %d windows of %v", tc.initWin, took, tc.windows, wait1170)
		}
		if w.BlockedLoop() {
			t.Fatal("reported a blocked loop")
		}
		if n := m.stalledStreams(); n != 0 || waitHeld1170(m) != 0 {
			t.Fatalf("after the verdict: %d records, waitHeld %d", n, waitHeld1170(m))
		}
	}
}

// A grant that comes inside the bank's cover is sent, and the wait goes on.
func TestWaiterGrantInsideTheSeedIsServed1170(t *testing.T) {
	m, s := waitRig1170(t, wait1170, 1<<20)
	go func() {
		time.Sleep(3*wait1170 + wait1170/2)
		s.SetWindowSize(100000)
		m.notifyStreamWindow(s.ID)
	}()
	var w SendWait
	took, err := run1170(s, &w, 4<<20)
	if err != nil || took < 3*wait1170 {
		t.Fatalf("err %v after %v, want nil after the grant at 3.5 windows", err, took)
	}
	if m.stalledStreams() != 1 || waitHeld1170(m) != 4<<20 {
		t.Fatalf("while the handler sends: %d records, waitHeld %d, want its record", m.stalledStreams(), waitHeld1170(m))
	}
	w.End(s, s.Gen())
	if m.stalledStreams() != 0 || waitHeld1170(m) != 0 {
		t.Fatalf("after End: %d records, waitHeld %d", m.stalledStreams(), waitHeld1170(m))
	}
}

// The connection window the peer raises moves the high mark connInFlight is measured
// from, through the frame the processor applies (not only through
// UpdateConnectionWindow).
func TestConnWindowUpdateFrameMovesTheHighMark1170(t *testing.T) {
	p, m, _ := wdSetup889(t)
	m.connHigh.Store(65535)
	m.connectionWindow = 65535
	m.connectionWindow -= 40000 // 40000 sent
	if got := m.connInFlight(); got != 40000 {
		t.Fatalf("in flight %d, want 40000", got)
	}
	upd := func(n uint32) {
		if err := p.handleWindowUpdate(&http2.WindowUpdateFrame{FrameHeader: http2.FrameHeader{}, Increment: n}); err != nil {
			t.Fatal(err)
		}
	}
	upd(30000) // the client reads and returns 30000
	if got := m.connInFlight(); got != 10000 {
		t.Fatalf("after a return of 30000: %d in flight, want 10000", got)
	}
	upd(1 << 20) // the client opens the window far beyond what was sent
	if got := m.connInFlight(); got != 0 || m.connHigh.Load() < 1<<20 {
		t.Fatalf("after opening beyond: %d in flight, high %d", got, m.connHigh.Load())
	}
}

// A grant that arrives as the window ends is not lost to the timer: the wait
// returns to send it (the window is open when the timer fires), it is not judged.
func TestWaiterGrantAtTheWindowEndIsNotJudged1170(t *testing.T) {
	m, s := waitRig1170(t, wait1170, 0)
	_ = m
	// The window opens without a notice just before the timer: only the timer's own
	// look at the windows can find it.
	go func() {
		time.Sleep(wait1170 / 2)
		s.SetWindowSize(100000)
	}()
	var w SendWait
	_, err := run1170(s, &w, 4<<20)
	w.End(s, s.Gen())
	if err != nil {
		t.Fatalf("err %v: a window that opened was judged as a stall", err)
	}
}

// A cancelled stream is never expired (the peer's RST_STREAM came first): the wait
// ends with context.Canceled, whichever the timer or the cancel reached first.
func TestWaiterCancelledStreamIsNotExpired1170(t *testing.T) {
	m, s := waitRig1170(t, wait1170, 0)
	_ = m
	go func() {
		time.Sleep(wait1170 / 4)
		s.Cancel()
	}()
	var w SendWait
	_, err := run1170(s, &w, 4<<20)
	w.End(s, s.Gen())
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want context.Canceled", err)
	}
	// And at the verdict itself: judgeWait of a cancelled stream does not expire.
	m2, s2 := waitRig1170(t, wait1170, 0)
	var w2 SendWait
	m2.beginWait(s2, s2.ID, &w2, 1000, s2.Gen())
	s2.Cancel()
	if v, _ := m2.judgeWait(s2, s2.ID, &w2, 1000); v != waitCancelled {
		t.Fatalf("verdict %v for a cancelled stream, want waitCancelled", v)
	}
	if m2.stalledStreams() != 0 {
		t.Fatal("the record of a cancelled stream stays")
	}
}

// The record of a live stream has gone (two goroutines on one stream, a removal that
// raced the timer): the wait is neither judged nor closed by anything else, so the
// judge remakes the record, without a seed, and goes on.
func TestWaiterMissingRecordIsRemade1170(t *testing.T) {
	m, s := waitRig1170(t, wait1170, 1<<20) // a seed of four windows, which a remade record must not have
	go func() {
		time.Sleep(wait1170 / 4)
		m.dropStall(s.ID)
	}()
	var w SendWait
	took, err := run1170(s, &w, 4<<20)
	w.End(s, s.Gen())
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("err %v, want os.ErrDeadlineExceeded: a wait without a record was never judged", err)
	}
	if took > 3*wait1170+500*time.Millisecond {
		t.Fatalf("reset after %v: the remade record took the seed (4 windows) or was not judged", took)
	}
	// Direct: no record and a live stream is remade, held, with no seed.
	m2, s2 := waitRig1170(t, wait1170, 1<<20)
	var w2 SendWait
	if v, end := m2.judgeWait(s2, s2.ID, &w2, 5000); v != waitHeld || end == 0 {
		t.Fatalf("no record: verdict %v end %d, want waitHeld and a window", v, end)
	}
	m2.stallMu.Lock()
	st := m2.stalls[s2.ID]
	ok := st != nil && st.waiter && st.bank == 0 && st.pending == 5000 && m2.waitHeldLocked() == 5000
	m2.stallMu.Unlock()
	if !ok {
		t.Fatalf("the remade record: %+v, waitHeld %d", st, waitHeld1170(m2))
	}
}

// With WriteTimeout off there is no record and no timer: only a grant or the end of
// the stream ends the wait.
func TestWaiterWithoutAWriteTimeoutHasNoRecord1170(t *testing.T) {
	m, s := waitRig1170(t, 0, 1<<20)
	done := make(chan error, 1)
	var w SendWait
	go func() { done <- s.AwaitSendWindowRate(&w, 1<<20) }()
	awaitWaiters889(t, m, 1)
	if n := m.stalledStreams(); n != 0 {
		t.Fatalf("%d records with WriteTimeout off", n)
	}
	select {
	case err := <-done:
		t.Fatalf("returned %v with nothing granted", err)
	case <-time.After(150 * time.Millisecond):
	}
	s.Cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want context.Canceled", err)
	}
	w.End(s, s.Gen())
}

// The record's books: made by the first block, credited by NoteWaitSent, ended by
// End or by the bytes running out; waitHeld follows; the sweep does not see it.
func TestWaiterRecordBooks1170(t *testing.T) {
	m, s := waitRig1170(t, time.Hour, 0)
	other := stalled889(m, 3, 200000) // a buffered stream beside it (not a tail: the grace would hold it)
	var w SendWait
	if end := m.beginWait(s, s.ID, &w, 10000, s.Gen()); end == 0 {
		t.Fatal("no window")
	}
	if waitHeld1170(m) != 10000 || m.stalledStreams() != 2 {
		t.Fatalf("waitHeld %d, %d records", waitHeld1170(m), m.stalledStreams())
	}
	// The connection holds the buffer and the waiter's bytes.
	m.stallMu.Lock()
	h := m.heldLocked(0)
	m.stallMu.Unlock()
	if h != 210000 {
		t.Fatalf("the connection holds %d, want 210000", h)
	}
	m.NoteWaitSent(s.ID, 4000)
	m.stallMu.Lock()
	st := m.stalls[s.ID]
	got := st.released == 4000 && st.pending == 6000 && m.waitHeldLocked() == 6000
	m.stallMu.Unlock()
	if !got {
		t.Fatalf("after a credit: %+v waitHeld %d", st, waitHeld1170(m))
	}
	m.NoteWaitSent(other.ID, 100) // a buffered tail is credited by the flush, not by this
	m.stallMu.Lock()
	rel := m.stalls[other.ID].released
	m.stallMu.Unlock()
	if rel != 0 {
		t.Fatalf("NoteWaitSent credited a buffered record: %d", rel)
	}
	// The sweep skips it, in the verdicts and in the hint.
	if out := m.ExpiredWrites(mono.Now()+int64(2*time.Hour), make([]uint32, 0, 8)); len(out) != 1 || out[0] != other.ID {
		t.Fatalf("the sweep expired %v, want only the buffered stream %d", out, other.ID)
	}
	m.dropStall(other.ID)
	if m.hints.WrDL.Load() != 0 {
		_ = m.ExpiredWrites(mono.Now(), make([]uint32, 0, 8))
	}
	if h := m.NextWriteDeadline(); h != 0 {
		t.Fatalf("hint %d with only a waiter: the sweep would spin", h)
	}
	m.NoteWaitSent(s.ID, 6000) // the rest goes out: the record ends with it
	if m.stalledStreams() != 0 || waitHeld1170(m) != 0 {
		t.Fatalf("after the last bytes: %d records, waitHeld %d", m.stalledStreams(), waitHeld1170(m))
	}
	// End after the record is gone is a no-op, and a second End too.
	w.End(s, s.Gen())
	w.End(s, s.Gen())
	// dropAllStalls zeroes waitHeld.
	var w2 SendWait
	m.beginWait(s, s.ID, &w2, 777, s.Gen())
	m.dropAllStalls()
	if waitHeld1170(m) != 0 || m.stalledStreams() != 0 {
		t.Fatalf("dropAllStalls: waitHeld %d, %d records", waitHeld1170(m), m.stalledStreams())
	}
}

// The record follows the handler's own count of what is left, whatever the credits
// said: a send that was not credited does not leave the books ahead of the handler.
func TestWaiterBooksFollowTheHandlersCount1170(t *testing.T) {
	m, s := waitRig1170(t, time.Millisecond, 1<<20) // a seed: the verdict holds
	var w SendWait
	m.beginWait(s, s.ID, &w, 10000, s.Gen())
	time.Sleep(5 * time.Millisecond) // the window ended: due
	// The handler sent 3000 and the credit was not made; it tells its rest to the judge.
	m.judgeWait(s, s.ID, &w, 7000)
	m.stallMu.Lock()
	st := m.stalls[s.ID]
	got := st != nil && st.pending == 7000 && m.waitHeldLocked() == 7000
	m.stallMu.Unlock()
	if !got {
		t.Fatalf("the record after the judge: %+v waitHeld %d, want pending 7000", st, waitHeld1170(m))
	}
}

// A stream is a waiter or a buffer, never both; if it ever were, the sweep judges
// the record and the waiter's judge defers to it.
func TestWaiterAndBufferNeverHaveTwoJudges1170(t *testing.T) {
	m, s := waitRig1170(t, wait1170, 0)
	var w SendWait
	m.beginWait(s, s.ID, &w, 300000, s.Gen())
	s.BufferOutbound(make([]byte, 200000), true) // noteBuffered on a waiter's stream
	m.stallMu.Lock()
	st := m.stalls[s.ID]
	conv := st != nil && !st.waiter && m.waitHeldLocked() == 0 && st.pending == 500000
	m.stallMu.Unlock()
	if !conv {
		t.Fatalf("the record after a buffer joined: %+v waitHeld %d", st, waitHeld1170(m))
	}
	if v, _ := m.judgeWait(s, s.ID, &w, 300000); v != waitHeld {
		t.Fatalf("the waiter's judge decided %v on the sweep's record", v)
	}
	if out := m.ExpiredWrites(mono.Now()+int64(wait1170)*2, make([]uint32, 0, 4)); len(out) != 1 {
		t.Fatalf("the sweep expired %v, want the stream (it judges now)", out)
	}
}

// The seed counts no more than what was sent since the stream's last record ended
// (review r2 F2): a dribbler that grants each Write's bytes late got a fresh seed of
// everything in flight for every Write.
func TestWriteSeedCountsOnlyWhatWasSentSinceTheLastRecord1170(t *testing.T) {
	_, m, _ := wdSetup889(t)
	m.initWin.Store(1 << 20) // 256 KiB of seed for a first record
	s := m.CreateStream(1)
	s.SetState(StateOpen)
	s.SetWindowSize(0)
	seed := func() int {
		s.mu.Lock()
		defer s.mu.Unlock()
		return m.seedLocked(s)
	}
	if got := seed(); got != 256<<10 {
		t.Fatalf("first record: seed %d, want the cap (256 KiB)", got)
	}
	s.mu.Lock()
	s.recordEnded()
	s.mu.Unlock()
	if got := seed(); got != 0 {
		t.Fatalf("nothing sent since the last record: seed %d, want 0", got)
	}
	s.mu.Lock()
	s.noteWritten(5000)
	s.mu.Unlock()
	if got := seed(); got != 5000 {
		t.Fatalf("5000 sent since: seed %d, want 5000", got)
	}
	s.mu.Lock()
	s.noteWritten(1 << 30)
	s.mu.Unlock()
	if got := seed(); got != 256<<10 {
		t.Fatalf("a lot sent since: seed %d, want the cap", got)
	}
}

// The detached streaming path of D2 (inline StreamWriter): each Write that buffers
// ends a record when the buffer drains, and the next one's seed counts only what
// the Write sent before it buffered.
func TestInlineStreamWritesDoNotReSeed1170(t *testing.T) {
	_, m, _ := wdSetup889(t)
	m.initWin.Store(1 << 20)
	s := m.CreateStream(1)
	s.SetState(StateOpen)
	s.SetWindowSize(0)
	gen := s.Gen()
	bank := func() int {
		m.stallMu.Lock()
		defer m.stallMu.Unlock()
		if st := m.stalls[1]; st != nil {
			return st.bank
		}
		return -1
	}
	if _, _, _, err := m.StreamWrite(s, gen, make([]byte, 100000), discard889); err != nil {
		t.Fatal(err)
	}
	if got := bank(); got != 256<<10 {
		t.Fatalf("first Write: seed %d, want 256 KiB", got)
	}
	s.SetWindowSize(100000) // the client grants this Write's bytes: the buffer drains, the record ends
	m.FlushOutbound(s, discard889)
	if got := bank(); got != -1 {
		t.Fatalf("the record stays after the buffer drained: bank %d", got)
	}
	s.SetWindowSize(0)
	if _, _, _, err := m.StreamWrite(s, gen, make([]byte, 100000), discard889); err != nil {
		t.Fatal(err)
	}
	if got := bank(); got != 0 {
		t.Fatalf("second Write, which sent nothing before it buffered: seed %d, want 0", got)
	}
}

// The idle allowance (option B of celeris#1170): ceil(in flight / what the
// connection released in the window), between writeIdleWindows and the cap.
func TestIdleAllowance1170(t *testing.T) {
	_, m, _ := wdSetup889(t)
	m.connHigh.Store(int32(1 << 30))
	atomicStoreCW := func(cw int32) { m.connectionWindow = cw }
	for _, tc := range []struct {
		inflight int64
		rel      int64
		want     int
	}{
		{0, 100000, writeIdleWindows},
		{300000, 100000, writeIdleWindows},
		{300001, 100000, 4},
		{1000000, 100000, 10},
		{1200000, 100000, 12},
		{1200001, 100000, writeIdleCapWindows},
		{1600000, 100000, writeIdleCapWindows},
		{1 << 28, 1000, writeIdleCapWindows},
		{1 << 20, 0, writeIdleWindows}, // a connection that moves released something; 0 is no basis for a quotient
	} {
		atomicStoreCW(int32(1<<30 - tc.inflight))
		if got := m.idleAllowance(tc.rel); got != tc.want {
			t.Errorf("in flight %d, released %d: allowance %d, want %d", tc.inflight, tc.rel, got, tc.want)
		}
	}
	if writeIdleCapWindows != 12 {
		t.Errorf("the cap is %d, decided 12", writeIdleCapWindows)
	}
}

// connInFlight follows the highest the window has been, and does not go negative.
func TestConnInFlight1170(t *testing.T) {
	m := NewManager()
	if got := m.connInFlight(); got != 0 {
		t.Fatalf("new: %d", got)
	}
	m.UpdateConnectionWindow(1 << 20) // the peer opens the window
	atomicSub := func(n int32) { m.connectionWindow -= n }
	atomicSub(300000)
	if got := m.connInFlight(); got != 300000 {
		t.Fatalf("after sending 300000: %d", got)
	}
	m.UpdateConnectionWindow(100000) // the peer returns some (the high mark follows only above it)
	if got := m.connInFlight(); got != 200000 {
		t.Fatalf("after a grant of 100000: %d", got)
	}
	m.UpdateConnectionWindow(1 << 20) // opens more than it consumed: the new high
	if got := m.connInFlight(); got != 0 {
		t.Fatalf("after opening beyond the high mark: %d", got)
	}
}

// The bound of an unread stream on a connection that moves, with the allowance at
// its cap (a long queue ahead in the socket): the seed spends 1+k windows, the
// allowance holds it 16 more, the next is the verdict. The documented 21 for a
// window of 256 KiB or more, 17 for the default one. Without a queue ahead the
// bounds are those of TestWriteUnreadStreamBounds889.
func TestUnreadStreamBoundWithAQueueAhead1170(t *testing.T) {
	for _, tc := range []struct {
		initWin  uint32
		inflight int64
		want     int
	}{
		{65535, 100 << 20, 1 + writeIdleCapWindows},
		{1 << 20, 100 << 20, 4 + writeIdleCapWindows + 1},
		{1 << 20, 0, 8},
		{65535, 0, 4},
		{1 << 20, 700000, 4 + 7 + 1}, // ceil(700000/ 100000-ish): see rate below
	} {
		_, m, _ := wdSetup889(t)
		m.initWin.Store(tc.initWin)
		m.connHigh.Store(int32(1<<30 + 65535)) // wdSetup's window, as the peer opened it
		m.connectionWindow = int32(1<<30+65535) - int32(tc.inflight)
		stalled889(m, 1, 8<<20)
		a := m.CreateStream(3)
		a.SetState(StateOpen)
		a.SetWindowSize(0)
		a.BufferOutbound(make([]byte, 64<<20), true)
		w := firstReset889(m, 1, mono.Now(), 60, func(int) {
			a.SetWindowSize(100000) // the sibling takes 100000 a window: the connection moves
			m.FlushOutbound(a, discard889)
			m.connectionWindow = int32(1<<30+65535) - int32(tc.inflight) // the client returns what it reads
		})
		if w != tc.want {
			t.Errorf("window %d, in flight %d: reset in window %d, want %d", tc.initWin, tc.inflight, w, tc.want)
		}
	}
}

// The allowance is fixed when the idle run begins: a queue that drains while the
// stream is idle does not shorten the run.
func TestIdleAllowanceIsFixedWhenTheRunBegins1170(t *testing.T) {
	_, m, _ := wdSetup889(t)
	m.initWin.Store(65535)
	m.connHigh.Store(int32(1<<30 + 65535))
	m.connectionWindow = int32(1<<30+65535) - 100<<20
	stalled889(m, 1, 8<<20)
	a := m.CreateStream(3)
	a.SetState(StateOpen)
	a.SetWindowSize(0)
	a.BufferOutbound(make([]byte, 64<<20), true)
	w := firstReset889(m, 1, mono.Now(), 60, func(win int) {
		a.SetWindowSize(100000)
		m.FlushOutbound(a, discard889)
		if win > 1 {
			m.connHigh.Store(0) // the queue is gone after the first window: a re-derived allowance would be 3
		}
	})
	if w != 1+writeIdleCapWindows {
		t.Fatalf("reset in window %d, want %d (the allowance of the first idle window, 16)", w, 1+writeIdleCapWindows)
	}
}

// While an event loop is stuck in one batch for half a WriteTimeout (and at least
// 2 s) a waiter that has waited a whole WriteTimeout is reset at its next
// judgement, whatever its seed and credit say; just under the threshold it is not.
func TestWaiterLoopBlockedFallback1170(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stuck  time.Duration // how long the loop has been in its batch when the waiter first blocks
		blocks bool
	}{
		{"just under the threshold", 1500 * time.Millisecond, false},
		{"just over the threshold", 2100 * time.Millisecond, true},
		{"no loop stuck", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, s := waitRig1170(t, wait1170, 1<<20) // the seed would hold it for 5 windows
			lw := NewLoopWatch()
			slot := lw.Slot()
			if tc.stuck > 0 {
				// A loop that is always this far into a batch (it re-enters as time passes).
				quit := make(chan struct{})
				defer close(quit)
				stamp := func() { slot.Enter((mono.Now() + int64(-tc.stuck))) }
				stamp()
				go func() {
					for {
						select {
						case <-quit:
							return
						case <-time.After(2 * time.Millisecond):
							stamp()
						}
					}
				}()
			}
			w := SendWait{Loops: lw}
			took, err := run1170(s, &w, 4<<20)
			w.End(s, s.Gen())
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("err %v", err)
			}
			if tc.blocks {
				if !w.BlockedLoop() || took > 3*wait1170+500*time.Millisecond {
					t.Fatalf("blocked=%v after %v: want the fallback at the first window", w.BlockedLoop(), took)
				}
			} else if w.BlockedLoop() || took < 4*wait1170 {
				t.Fatalf("blocked=%v after %v: the rule's bound (5 windows) applies", w.BlockedLoop(), took)
			}
		})
	}
}

// An idle standby loop is not a stuck one: it stamps nothing (it waits), and a loop
// that left its batch clears its stamp.
func TestLoopWatch1170(t *testing.T) {
	lw := NewLoopWatch()
	a, b := lw.Slot(), lw.Slot()
	now := mono.Now()
	if lw.BlockedFor(now, 1) {
		t.Fatal("idle loops read as stuck")
	}
	a.Enter(now - int64(time.Second))
	if !lw.BlockedFor(now, int64(500*time.Millisecond)) || lw.BlockedFor(now, int64(2*time.Second)) {
		t.Fatal("a batch of one second: stuck for 500 ms, not for 2 s")
	}
	a.Leave()
	b.Enter(now)
	if lw.BlockedFor(now, int64(time.Millisecond)) {
		t.Fatal("a batch that has just begun, or one that ended, reads as stuck")
	}
	var nilSlot *LoopSlot
	nilSlot.Enter(1)
	nilSlot.Leave() // a loop without a slot (a test) is not a crash
	if loopStuckFor(int64(time.Second)) != int64(2*time.Second) || loopStuckFor(int64(10*time.Second)) != int64(5*time.Second) {
		t.Fatal("the threshold is half a WriteTimeout, at least 2 s")
	}
}

// An idle run that begins in the tail branch has an allowance too (review r10 F3): a
// tail window, then a window in which a sibling's last bytes move the connection, was
// reset at once (the allowance was only set by the moving branch), where the rule before
// celeris#1170 held it.
func TestIdleRunThatBeginsInATailKeepsAnAllowance1170(t *testing.T) {
	m := NewManager()
	m.SetWriteTimeout(time.Second)
	a := &stall{held: 10, pending: 10, connHeld: 20}
	b := &stall{held: 10, pending: 10, connHeld: 20}
	m.stalls = map[uint32]*stall{1: a, 3: b}
	m.stallN.Store(2)
	now := mono.Now()
	m.stallMu.Lock()
	defer m.stallMu.Unlock()
	h1 := m.holdsLocked(a, false, now)
	_ = m.holdsLocked(b, false, now)
	m.connReleased.Add(10) // b's bytes go out in window 2
	b.released, b.pending = 10, 0
	h2 := m.holdsLocked(a, false, now+int64(time.Second))
	if !h1 || !h2 {
		t.Fatalf("window 1 hold=%v, window 2 hold=%v (idle %d, allowance %d): a tail that waited one window and then saw the connection move was reset", h1, h2, a.idle, a.idleMax)
	}
}

// The allowance of an idle run is the largest the run has seen, within the cap
// (review r10 F3): a fast first window (the connection released a lot at once) must not
// fix a small allowance for the whole run.
func TestIdleAllowanceIsTheLargestOfTheRun1170(t *testing.T) {
	run := func(r1, r2 int64) int {
		m := NewManager()
		m.SetWriteTimeout(time.Second)
		m.connHigh.Store(16 << 20)
		m.connectionWindow = 0 // 16 MiB in flight
		st := &stall{held: 1 << 20, pending: 1 << 20, connHeld: 8 << 20}
		other := &stall{held: 1 << 20, pending: 1 << 20, connHeld: 8 << 20}
		m.stalls = map[uint32]*stall{1: st, 3: other}
		m.stallN.Store(2)
		now := mono.Now()
		m.stallMu.Lock()
		defer m.stallMu.Unlock()
		for w := 1; w <= 60; w++ {
			r := r2
			if w == 1 {
				r = r1
			}
			m.connReleased.Add(r)
			now += int64(time.Second)
			if !m.holdsLocked(st, false, now) {
				return w
			}
		}
		return 0
	}
	steady := run(1<<20, 1<<20)
	fast := run(4<<20, 1<<20) // the run begins in a window in which 4 MiB were released
	if fast != steady {
		t.Fatalf("reset in window %d after a fast first window, %d when steady: the first window fixed the allowance", fast, steady)
	}
}

// A connection that moved lately is still moving through the windows the bank covers
// (four) in which it released nothing (review r10 F1: Go's Transport returns connection
// window in about 1 MiB steps, so some 1 s windows at 1 MB/s have neither a grant nor a
// send), and the verdict is the first window after them. What carries is what the OTHER
// streams released: a stream's own release does not shelter it in the next window.
func TestEmptyWindowsOfAMovingConnectionAreHeldUpToTheHorizon1170(t *testing.T) {
	// Stream 1 takes 20000 a window (over its share, under its floor) beside stream 3,
	// which moves the connection in the windows moves(w) says.
	run := func(moves func(w int) bool) int {
		_, m, _ := wdSetup889(t)
		m.initWin.Store(0)
		a := stalled889(m, 1, 64<<20)
		b := stalled889(m, 3, 64<<20)
		start := mono.Now()
		return firstReset889(m, 1, start, 40, func(w int) {
			a.SetWindowSize(20000)
			m.FlushOutbound(a, discard889)
			if moves(w) {
				b.SetWindowSize(70000)
				m.FlushOutbound(b, discard889)
			}
		})
	}
	// The sibling moves in windows 1 to 5, then stops: stream 1, which takes its share,
	// is held through the windows the bank covers (6, 7 and 8: the horizon) and reset in
	// the fourth.
	if got := run(func(w int) bool { return w <= 5 }); got != 5+writeBankWindows {
		t.Errorf("the sibling stops after window 5: reset in window %d, want %d (%d empty windows are held)", got, 5+writeBankWindows, writeBankWindows-1)
	}
	// Empty windows in the middle of a moving connection, up to the horizon, end nothing.
	if got := run(func(w int) bool { return w < 4 || w > 6 }); got != 0 {
		t.Errorf("three empty windows in the middle: reset in window %d, want never", got)
	}
	// One more does.
	if got := run(func(w int) bool { return w < 4 || w > 7 }); got != 7 {
		t.Errorf("four empty windows in a row: reset in window %d, want 7", got)
	}
}

// logCount1170 is a slog handler that counts the records it gets.
type logCount1170 struct {
	n    atomic.Int32
	last atomic.Value
}

func (h *logCount1170) Enabled(context.Context, slog.Level) bool { return true }
func (h *logCount1170) Handle(_ context.Context, r slog.Record) error {
	h.n.Add(1)
	h.last.Store(r.Message)
	return nil
}
func (h *logCount1170) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *logCount1170) WithGroup(string) slog.Handler      { return h }

// The fallback tells the operator, once per episode: the rate rule is off for the
// server while a loop is stuck, and nothing else says so (review r10 M1).
func TestLoopWatchTellsAnEpisodeOnce1170(t *testing.T) {
	var h logCount1170
	lw := NewLoopWatch()
	lw.SetLogger(slog.New(&h))
	slot := lw.Slot()
	wt := int64(time.Second)
	now := mono.Now()
	for i := 0; i < 5; i++ { // five judgements that see the loop stuck: one line
		slot.Enter(now - int64(3*time.Second))
		if idx, _, ok := lw.stuck(now, loopStuckFor(wt)); ok {
			lw.noteStuck(idx, 0, wt)
		}
	}
	if got := h.n.Load(); got != 1 {
		t.Fatalf("%d lines for one episode, want 1", got)
	}
	slot.Leave() // it ends: a judgement that finds no loop stuck ends the episode
	lw.noteClear()
	slot.Enter(now - int64(3*time.Second))
	lw.noteStuck(0, 0, wt)
	if got := h.n.Load(); got != 2 {
		t.Fatalf("%d lines after a second episode, want 2", got)
	}
	none := NewLoopWatch() // no logger: nothing, no crash
	none.noteStuck(0, 0, wt)
}

// The windows a connection is held "moving" by the horizon alone count as idle windows of
// the stream's run (review r11 N1): the worst case of an abandoned stream next to
// siblings that keep the connection moving is the seed plus the allowance plus one, 17
// windows (13 without a seed), and not more however the siblings pace themselves. Without
// the count, a decoy that releases a floor in one window out of four held it for 49 windows
// (53 with the seed). In flight: 16 MiB (the allowance is the cap), stream 1 never
// granted, stream 3 the decoy.
func TestHorizonWindowsAreIdleWindows1170(t *testing.T) {
	run := func(seed bool, moves func(w int) bool) int {
		_, m, _ := wdSetup889(t)
		if seed {
			m.initWin.Store(1 << 20) // the client's initial stream window: the seed covers four floors
		}
		m.connHigh.Store(1 << 30)
		stalled889(m, 1, 64<<20)
		b := stalled889(m, 3, 64<<20)
		m.connectionWindow = 1<<30 - 16<<20
		return firstReset889(m, 1, mono.Now(), 80, func(w int) {
			if moves(w) {
				b.SetWindowSize(70000)
				m.FlushOutbound(b, discard889)
			}
			m.connectionWindow = 1<<30 - 16<<20
		})
	}
	every := func(int) bool { return true }
	fourth := func(w int) bool { return w%4 == 1 }
	for _, tc := range []struct {
		name  string
		moves func(w int) bool
		want  int // without the seed
	}{
		{"a decoy in every window", every, 1 + writeIdleCapWindows},
		{"a decoy in one window out of four", fourth, 1 + writeIdleCapWindows},
		{"a decoy that stops after three windows", func(w int) bool { return w <= 3 }, 3 + writeBankWindows},
	} {
		if got := run(false, tc.moves); got != tc.want {
			t.Errorf("%s: reset in window %d, want %d", tc.name, got, tc.want)
		}
	}
	if got := run(true, fourth); got != writeBankWindows+1+writeIdleCapWindows {
		t.Errorf("with the seed, a decoy in one window out of four: reset in window %d, want %d", got, writeBankWindows+1+writeIdleCapWindows)
	}
}

// Each idle run has its own allowance (review r11 NIT): the running maximum starts again
// when the stream takes its share and a new run begins, so a long queue that has drained
// does not leave the next run with the allowance of the first.
func TestIdleAllowanceStartsAgainWithEachRun1170(t *testing.T) {
	_, m, _ := wdSetup889(t)
	m.connHigh.Store(1 << 30)
	a := stalled889(m, 1, 64<<20)
	b := stalled889(m, 3, 64<<20)
	m.connectionWindow = 1<<30 - 16<<20 // 16 MiB in flight: the first run has the cap
	got := firstReset889(m, 1, mono.Now(), 80, func(w int) {
		b.SetWindowSize(70000) // the connection moves in every window
		m.FlushOutbound(b, discard889)
		switch w {
		case 3: // stream 1 takes its share: the run ends
			a.SetWindowSize(20000)
			m.FlushOutbound(a, discard889)
		case 4: // the queue has drained: no bytes in flight for the second run
			m.connectionWindow = 1 << 30
		}
	})
	if want := 3 + writeIdleWindows + 1; got != want {
		t.Fatalf("reset in window %d, want %d: the second run (window 4 on, nothing in flight) must have the minimum allowance, not the first run's", got, want)
	}
}

// celeris#1759: the abort intent of a stream whose owner has closed it.

// abortSlack1759 is how much earlier than abortStallBound a test lets a cut come
// before it calls it a cut at once (the timer and the scheduler).
const abortSlack1759 = 300 * time.Millisecond

// AbortIntentUse sets the bit under the use lock, a call whose use is over (a
// stale gen, or the use ended) is refused and sets nothing, and the bit is
// cleared with the stream's flags when the object is reset for its next use
// (resetLocked, which resetAndPool runs, and ResetH2StreamInline).
func TestAbortIntentUseSetsAClearableBit1759(t *testing.T) {
	m, s := waitRig1170(t, wait1170, 0)
	bit := func(s *Stream) bool { return s.flags.Load()&flagAbortIntent != 0 }
	if bit(s) {
		t.Fatal("a new stream has the abort intent")
	}
	// A gen that is not the use's: refused.
	s.AbortIntentUse(s.Gen() + 1)
	if bit(s) {
		t.Fatal("a call with a stale gen set the intent")
	}
	s.AbortIntentUse(s.Gen())
	if !bit(s) {
		t.Fatal("AbortIntentUse did not set the intent")
	}
	// Sticky, and idempotent.
	s.AbortIntentUse(s.Gen())
	if !bit(s) {
		t.Fatal("a second call cleared the intent")
	}
	// The bit shares the word with the flags a reset clears: resetLocked is what
	// resetAndPool runs under s.mu.
	s.mu.Lock()
	s.resetLocked()
	s.mu.Unlock()
	if bit(s) || s.flags.Load() != 0 {
		t.Fatalf("flags %#x after the reset, want 0: the intent would reach the stream's next use", s.flags.Load())
	}
	// The use that has ended refuses the call.
	s2 := openStream893(t, m, 3)
	gen := s2.Gen()
	s2.EndUse()
	s2.AbortIntentUse(gen)
	if bit(s2) {
		t.Fatal("a call after the use ended set the intent")
	}
	// The inline reset (ResetH2StreamInline) clears it too.
	s3 := openStream893(t, m, 5)
	s3.AbortIntentUse(s3.Gen())
	if !bit(s3) {
		t.Fatal("AbortIntentUse did not set the intent on an inline stream")
	}
	ResetH2StreamInline(s3, 7)
	if bit(s3) {
		t.Fatal("ResetH2StreamInline left the abort intent")
	}
}

// With the intent set the wait for the window ends with ErrAbortStall after
// abortStallBound without a grant (and not before), is woken by the call that
// sets the intent (a wait that began before it), and a grant before the bound is
// progress: the wait returns nil. The 2 s bound is real time.
func TestAbortIntentBoundsTheWaitForWindow1759(t *testing.T) {
	t.Run("no-grant", func(t *testing.T) {
		m, s := waitRig1170(t, 0, 0) // WriteTimeout off: only the abort bound ends the wait
		_ = m
		var w SendWait
		type res struct {
			took time.Duration
			err  error
		}
		done := make(chan res, 1)
		go func() {
			took, err := func() (time.Duration, error) {
				t0 := time.Now()
				err := s.AwaitSendWindowRateUse(s.Gen(), &w, 1000)
				return time.Since(t0), err
			}()
			done <- res{took, err}
		}()
		time.Sleep(100 * time.Millisecond) // the wait is parked
		t0 := time.Now()
		s.AbortIntentUse(s.Gen())
		select {
		case r := <-done:
			w.End(s, s.Gen())
			if !errors.Is(r.err, ErrAbortStall) {
				t.Fatalf("err %v, want ErrAbortStall", r.err)
			}
			if since := time.Since(t0); since < abortStallBound()-200*time.Millisecond || since > abortStallBound()+1500*time.Millisecond {
				t.Fatalf("the wait ended %v after the intent, want about %v", since, abortStallBound())
			}
		case <-time.After(abortStallBound() + 5*time.Second):
			t.Fatal("the wait did not end")
		}
	})
	t.Run("grant-is-progress", func(t *testing.T) {
		m, s := waitRig1170(t, 0, 0)
		var w SendWait
		done := make(chan error, 1)
		go func() { done <- s.AwaitSendWindowRateUse(s.Gen(), &w, 1000) }()
		time.Sleep(50 * time.Millisecond)
		s.AbortIntentUse(s.Gen())
		time.Sleep(300 * time.Millisecond)
		s.SetWindowSize(100000)
		m.notifyStreamWindow(s.ID)
		select {
		case err := <-done:
			w.End(s, s.Gen())
			if err != nil {
				t.Fatalf("err %v, want nil: a grant that opens the windows is progress", err)
			}
		case <-time.After(abortStallBound()):
			t.Fatal("the wait did not return on the grant")
		}
	})
	t.Run("intent-before-the-wait", func(t *testing.T) {
		_, s := waitRig1170(t, 0, 0)
		s.AbortIntentUse(s.Gen()) // before the wait registers: the wait reads it after it does
		var w SendWait
		t0 := time.Now()
		err := s.AwaitSendWindowRateUse(s.Gen(), &w, 1000)
		w.End(s, s.Gen())
		took := time.Since(t0)
		if !errors.Is(err, ErrAbortStall) {
			t.Fatalf("err %v after %v, want ErrAbortStall", err, took)
		}
		if took < abortStallBound()-abortSlack1759 || took > abortStallBound()+1500*time.Millisecond {
			t.Fatalf("the wait ended after %v, want about %v (not before %v: a cut at once, or a bound that was not armed)", took, abortStallBound(), abortStallBound()-abortSlack1759)
		}
	})
	// A wake that does not open the windows is not progress: the bound is not
	// restarted. The connection window is shut, a grant raises the stream's only
	// (the windows are not open: both must be), and no more grants come: the cut
	// is abortStallBound after the first sighting of the intent, not after the
	// grant.
	t.Run("a-grant-that-does-not-open-the-windows-does-not-restart-the-bound", func(t *testing.T) {
		m, s := waitRig1170(t, 0, 0)
		atomic.StoreInt32(&m.connectionWindow, 0)
		var w SendWait
		type res struct {
			at  time.Time
			err error
		}
		done := make(chan res, 1)
		go func() {
			err := s.AwaitSendWindowRateUse(s.Gen(), &w, 1000)
			done <- res{time.Now(), err}
		}()
		time.Sleep(50 * time.Millisecond) // parked
		t0 := time.Now()
		s.AbortIntentUse(s.Gen())
		time.Sleep(1500 * time.Millisecond)
		s.SetWindowSize(100000) // the stream's window opens, the connection's does not
		m.notifyStreamWindow(s.ID)
		select {
		case r := <-done:
			w.End(s, s.Gen())
			if !errors.Is(r.err, ErrAbortStall) {
				t.Fatalf("err %v, want ErrAbortStall: a grant that did not open the windows ended the wait differently", r.err)
			}
			// The wake comes at 1.5 s; a restart of the bound would end the wait at
			// about 3.5 s. The upper bound is 3.0 s (abortStallBound + 1 s): 0.5 s
			// from a restart, and 1.0 s over the bound itself (the other bounds of
			// this file allow 1.5 s, which would reach the restart).
			if took := r.at.Sub(t0); took < abortStallBound()-abortSlack1759 || took > abortStallBound()+time.Second {
				t.Fatalf("cut %v after the intent, want about %v: a grant that does not open the windows must not restart the bound (that would be about %v)", took, abortStallBound(), 1500*time.Millisecond+abortStallBound())
			}
		case <-time.After(abortStallBound() + 4*time.Second):
			t.Fatal("the wait did not end")
		}
	})
}

// The mark of the abort's own reset (CancelFirstAbort, AbortReset): set when the
// abort cancels the stream first, not when the peer's reset or the stall judge's
// verdict did (CancelFirst), and not for a use that is over. Client.Close returns
// nil only after its own abort (celeris#1759).
func TestAbortResetMarkIsOursOnly1759(t *testing.T) {
	m, _ := waitRig1170(t, wait1170, 0)
	t.Run("our own abort", func(t *testing.T) {
		s := openStream893(t, m, 3)
		gen := s.Gen()
		if s.AbortReset(gen) {
			t.Fatal("a live stream is marked")
		}
		if !s.CancelFirstAbort() {
			t.Fatal("CancelFirstAbort did not cancel a live stream")
		}
		if !s.IsCancelled() || !s.AbortReset(gen) {
			t.Fatalf("cancelled %v, marked %v, want both", s.IsCancelled(), s.AbortReset(gen))
		}
		if s.CancelFirstAbort() || s.CancelFirst() {
			t.Fatal("a second reset of the stream says it was first")
		}
		if s.AbortReset(gen + 1) {
			t.Fatal("a call for another use reads the mark")
		}
	})
	t.Run("the peer first", func(t *testing.T) {
		s := openStream893(t, m, 5)
		s.Cancel() // the peer's RST_STREAM, as the processor applies it
		if s.CancelFirstAbort() {
			t.Fatal("the abort says it cancelled a stream the peer had cancelled")
		}
		if s.AbortReset(s.Gen()) {
			t.Fatal("a stream the peer reset is marked as the abort's")
		}
	})
	t.Run("the judge", func(t *testing.T) {
		s := openStream893(t, m, 7)
		if !s.CancelFirst() { // the judge's reset: resetStreamOnce
			t.Fatal("CancelFirst did not cancel")
		}
		if s.AbortReset(s.Gen()) {
			t.Fatal("a stream the judge reset is marked as the abort's")
		}
	})
	t.Run("the mark is cleared with the stream", func(t *testing.T) {
		s := openStream893(t, m, 9)
		s.CancelFirstAbort()
		s.mu.Lock()
		s.resetLocked()
		s.mu.Unlock()
		if s.flags.Load()&flagAbortReset != 0 {
			t.Fatal("the mark outlived the use")
		}
	})
}
