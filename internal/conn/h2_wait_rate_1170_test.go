package conn

import (
	"context"
	"errors"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// celeris#1170 (review r2 F4): the reset of a wait that was judged goes only if the
// call cancelled the stream. A stream the peer reset between the verdict and the
// enqueue (its RST_STREAM was processed in between) gets no second RST_STREAM
// (RFC 9113 §5.1), which #906's expiry sent.
// celeris#1759: sendRest (a response a pool handler sends itself) shares the wait
// with a StreamWriter's Write, so it also sees the abort intent of a stream whose
// owner closed it. With the intent set and the peer granting no window, the wait
// ends with stream.ErrAbortStall after the 2 s bound, and sendRest must reset the
// stream (CANCEL, once): it used to return nil there and leave the stream
// half-open, with no record for the stall judge to end it. It fails if sendRest
// maps the error to nil (no RST_STREAM reaches the wire). Real time: the bound is
// 2 s.
func TestSendRestResetsAStreamWhoseOwnerClosedItAndWhosePeerGrantsNothing1759(t *testing.T) {
	w := newWaitBound893(t, "async", time.Hour) // the judge's window is an hour: only the intent can end the wait
	time.Sleep(150 * time.Millisecond)          // the handler is blocked in sendRest
	s, ok := w.st.processor.GetManager().GetStream(1)
	if !ok {
		t.Fatal("no stream 1")
	}
	t0 := time.Now()
	s.AbortIntentUse(s.Gen())
	select {
	case <-w.done:
	case <-time.After(6 * time.Second):
		t.Fatal("sendRest did not return: the abort intent did not end its wait")
	}
	if took := time.Since(t0); took < 1700*time.Millisecond || took > 3500*time.Millisecond {
		t.Fatalf("the wait ended after %v, want about 2 s (the abort bound)", took)
	}
	w.st.DrainWriteQueue(w.write)
	frames, _, ended, rst := w.wire1()
	if len(rst) != 1 || rst[0] != http2.ErrCodeCancel || len(frames) == 0 || frames[len(frames)-1] != "RST_STREAM" {
		t.Fatalf("stream 1 on the wire: %v, RST_STREAM codes %v; want one RST_STREAM(CANCEL), last", frames, rst)
	}
	if ended {
		t.Error("the response ended (END_STREAM) though its body was not sent")
	}
	w.mu.Lock()
	marked := w.abortMarked
	w.mu.Unlock()
	if !marked {
		t.Error("sendRest's abort reset did not mark the stream as the abort's own (Client.Close would return its cancellation)")
	}
}

// The mark of the abort's own reset is set by abortStalled (WriteUse's branch) and
// not by the stall judge's reset (resetStreamUse with INTERNAL_ERROR) nor by a
// peer's reset that came first (celeris#1759; sendRest's branch is checked by the
// test above, in the rig). abortStalled returns the cancellation either way.
func TestAbortStalledMarksOnlyItsOwnReset1759(t *testing.T) {
	newRig := func(t *testing.T) (*h2ResponseAdapter, *stream.Stream) {
		t.Helper()
		m := stream.NewManager()
		s := m.CreateStream(1)
		s.SetState(stream.StateOpen)
		return &h2ResponseAdapter{writeQueue: &h2ShardedQueue{}}, s
	}
	t.Run("abortStalled", func(t *testing.T) {
		a, s := newRig(t)
		if err := a.abortStalled(s, s.Gen()); !errors.Is(err, context.Canceled) {
			t.Fatalf("abortStalled returned %v, want context.Canceled", err)
		}
		if !s.IsCancelled() || !s.AbortReset(s.Gen()) || !a.AbortReset(s, s.Gen()) {
			t.Fatal("the abort's own reset did not cancel and mark the stream")
		}
	})
	t.Run("the judge's reset", func(t *testing.T) {
		a, s := newRig(t)
		a.resetStreamUse(s, s.Gen(), http2.ErrCodeInternal)
		if !s.IsCancelled() || s.AbortReset(s.Gen()) {
			t.Fatalf("cancelled %v, marked %v: the judge's reset is not the abort's", s.IsCancelled(), s.AbortReset(s.Gen()))
		}
		_ = a.abortStalled(s, s.Gen()) // a second reset: nothing changes
		if s.AbortReset(s.Gen()) {
			t.Fatal("an abort that came after the judge's reset marked the stream")
		}
	})
	t.Run("the peer's reset", func(t *testing.T) {
		a, s := newRig(t)
		s.Cancel() // the peer's RST_STREAM
		_ = a.abortStalled(s, s.Gen())
		if s.AbortReset(s.Gen()) {
			t.Fatal("an abort that came after the peer's reset marked the stream")
		}
	})
}

func TestWaitExpiryAfterThePeersResetSendsNoSecondRST1170(t *testing.T) {
	for _, tc := range []struct {
		name       string
		peerFirst  bool
		wantResets int
	}{{"the server alone", false, 1}, {"the peer reset it first", true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWaitBound893(t, "async", time.Hour) // the handler waits; its own timer will not fire
			time.Sleep(150 * time.Millisecond)          // it is blocked in sendRest
			s, ok := w.st.processor.GetManager().GetStream(1)
			if !ok {
				t.Fatal("no stream 1")
			}
			if tc.peerFirst {
				s.Cancel() // the peer's RST_STREAM, as the processor applies it
			}
			w.st.adapter.resetStreamOnce(s, http2.ErrCodeInternal)
			<-w.done // the cancel ends the handler's wait
			w.st.DrainWriteQueue(w.write)
			_, _, _, rst := w.wire1()
			if len(rst) != tc.wantResets {
				t.Fatalf("%d RST_STREAM frames on the wire (%v), want %d", len(rst), rst, tc.wantResets)
			}
		})
	}
}
