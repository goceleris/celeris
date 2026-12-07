package std

import (
	"errors"
	"os"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// The std writer guard (detachedWriter) is installed when the handler takes
// its StreamWriter (StreamTaken) or detaches (StreamDetached); a call made after
// the handler returned is refused with stream.ErrStreamEnded and never reaches
// net/http, which does not survive it.

// A handler that takes its StreamWriter and then detaches (what sse.New does)
// must still get what Detach gives std (celeris#855): the write deadline
// net/http armed is cleared, the watchdog bound is set from WriteTimeout and the
// poke is registered on the engine's base context. A guard that StreamDetached
// took for "already detached" would leave all three out and cut the stream at
// WriteTimeout.
func TestStreamTakenThenDetachedKeepsTheDetach855(t *testing.T) {
	e, cancel := engine855(time.Second)
	defer cancel()
	w := newDLWriter855()
	rw := &stdResponseWriter{w: w, eng: e}

	rw.StreamTaken()
	rw.StreamTaken() // idempotent
	if got := w.take(); len(got) != 0 {
		t.Fatalf("taking the writer set %v, want nothing", got)
	}
	dw, ok := rw.w.(*detachedWriter)
	if !ok || dw.d.Load() != nil {
		t.Fatalf("after StreamTaken: %T, d set: %v", rw.w, ok && dw.d.Load() != nil)
	}

	rw.StreamDetached()
	if got, want := w.take(), []string{"w:zero"}; !eq855(got, want) {
		t.Fatalf("StreamDetached after StreamTaken set %v, want %v (the write deadline cleared)", got, want)
	}
	if dw.d.Load() == nil || dw.d.Load().wt != time.Second {
		t.Fatalf("the watchdog bound was not set: %+v", dw.d.Load())
	}
	rw.StreamDetached() // a second call changes nothing
	if got := w.take(); len(got) != 0 {
		t.Fatalf("a second StreamDetached set %v", got)
	}

	// the poke is registered: the drain budget running out fails the writes
	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for !w.deadlinePassed() {
		if time.Now().After(deadline) {
			t.Fatal("the drain budget ran out and the stream's write deadline was not set in the past")
		}
		time.Sleep(time.Millisecond)
	}
	rw.streamEnded()
}

// Detach without taking a writer first is what it was: StreamDetached installs
// the guard itself.
func TestStreamDetachedWithoutTakenInstallsTheGuard855(t *testing.T) {
	w := newDLWriter855()
	rw := &stdResponseWriter{w: w}
	rw.StreamDetached()
	dw, ok := rw.w.(*detachedWriter)
	if !ok || dw.d.Load() == nil {
		t.Fatalf("StreamDetached left %T", rw.w)
	}
}

// Every call of a guarded writer after the handler returned is refused, for a
// writer that was taken and for one that was taken and detached.
func TestGuardedWriterRefusesCallsAfterTheHandlerReturned(t *testing.T) {
	for _, detach := range []bool{false, true} {
		name := "taken"
		if detach {
			name = "taken+detached"
		}
		t.Run(name, func(t *testing.T) {
			e, cancel := engine855(time.Second)
			defer cancel()
			w := newDLWriter855()
			rw := &stdResponseWriter{w: w, eng: e}
			rw.StreamTaken()
			if detach {
				rw.StreamDetached()
			}
			s := stream.NewH1Stream(1)
			defer s.Release()
			if err := rw.Write(s, []byte("x")); err != nil {
				t.Fatalf("a Write before the return: %v", err)
			}
			w.take()
			rw.handlerReturned()
			for call, err := range map[string]error{
				"Write":       rw.Write(s, []byte("late")),
				"WriteHeader": rw.WriteHeader(s, 200, [][2]string{{"x", "y"}}),
				"Flush":       rw.Flush(s),
				"Close":       rw.Close(s),
			} {
				if !errors.Is(err, stream.ErrStreamEnded) {
					t.Errorf("%s after the return = %v, want ErrStreamEnded", call, err)
				}
			}
			if _, err := rw.Hijack(s); !errors.Is(err, stream.ErrStreamEnded) {
				t.Errorf("Hijack after the return = %v, want ErrStreamEnded", err)
			}
			if got := w.take(); len(got) != 0 {
				t.Fatalf("calls after the return reached the writer: %v", got)
			}
			rw.streamEnded()
		})
	}
}

// A write that a goroutine is parked in when the handler returns is misuse: it
// is cut at once, so neither the return nor a Shutdown waits for a client that
// reads nothing, whatever the WriteTimeout. That write returns an error; the
// calls after it return ErrStreamEnded.
func TestHandlerReturnCutsAParkedWrite(t *testing.T) {
	for _, tc := range []struct {
		name   string
		wt     time.Duration
		detach bool
	}{
		{"taken-only", 0, false},
		{"detached/WriteTimeout-none", -1, true},
		{"detached/WriteTimeout-set", time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, cancel := engine855(tc.wt)
			defer cancel()
			w := newDLWriter855()
			w.park.Store(true)
			rw := &stdResponseWriter{w: w, eng: e}
			rw.StreamTaken()
			if tc.detach {
				rw.StreamDetached()
			}
			s := stream.NewH1Stream(1)
			defer s.Release()
			started := make(chan struct{})
			w.inWrite = func() { close(started) }
			res := make(chan error, 1)
			go func() { res <- rw.Write(s, []byte("late")) }()
			<-started

			t0 := time.Now()
			rw.handlerReturned()
			if d := time.Since(t0); d > time.Second {
				t.Fatalf("the handler's return waited %v for the parked write", d)
			}
			select {
			case err := <-res:
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("the parked write returned %v, want a deadline error", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("the parked write was not cut")
			}
			if err := rw.Write(s, []byte("x")); !errors.Is(err, stream.ErrStreamEnded) {
				t.Fatalf("a Write after the cut = %v, want ErrStreamEnded", err)
			}
			rw.streamEnded()
		})
	}
}
