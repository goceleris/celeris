//go:build linux

package iouring

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"

	"github.com/goceleris/celeris/internal/conn"
	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/internal/wakefd"
)

// A StreamWriter's Flush before Detach returns only the error an earlier
// WriteHeader, Write or Close latched: it asks the engine's write-error query
// nothing, so a conn the engine tore down since the last Write is reported by
// the next Write, not by the Flush (celeris#1583). These tests drive the real
// adapter over this engine's real query (initProtocol installs it), through
// ProcessH1 on a worker with no ring: nothing here sends.

// handlerFunc1583 is a stream.Handler that runs f on the request.
type handlerFunc1583 func(context.Context, *stream.Stream) error

func (f handlerFunc1583) HandleStream(ctx context.Context, s *stream.Stream) error { return f(ctx, s) }

// serve1583 runs one request through ProcessH1 on a fresh conn with f as the
// handler, and fails the test if the handler did not run.
func serve1583(t *testing.T, f func(cs *connState, s *stream.Stream, sw stream.Streamer)) {
	t.Helper()
	w := &Worker{detachedConns: new(atomic.Int64), wakeFD: wakefd.New(-1), bytesWritten: new(atomic.Uint64)}
	cs := &connState{fd: -1}
	cs.protocol.Store(int32(engine.HTTP1))
	cs.writeFn = func([]byte) {}
	w.initProtocol(cs)
	ran := false
	h := handlerFunc1583(func(_ context.Context, s *stream.Stream) error {
		ran = true
		f(cs, s, s.ResponseWriter.(stream.Streamer))
		return nil
	})
	_ = conn.ProcessH1(context.Background(), []byte("GET /x HTTP/1.1\r\nHost: x\r\n\r\n"), cs.h1State, h, cs.writeFn)
	if !ran {
		t.Fatal("the handler did not run")
	}
}

// The engine tears the conn down while the handler runs: the Flush returns nil
// and the conn is still torn down (so a Flush that asked the query would have
// returned ErrConnClosed), the next Write reports it and wraps net.ErrClosed,
// and from then on Flush returns the error the Write latched.
func TestFlushBeforeDetachDoesNotReportATornDownConn1583(t *testing.T) {
	serve1583(t, func(cs *connState, s *stream.Stream, sw stream.Streamer) {
		if err := sw.WriteHeader(s, 200, nil); err != nil {
			t.Errorf("WriteHeader: %v", err)
		}
		if err := sw.Write(s, []byte("one")); err != nil {
			t.Errorf("Write on a healthy conn: %v", err)
		}
		cs.asyncClosed.Store(true) // the engine closes the conn while the handler runs
		if err := cs.StreamWriteErr(0); !errors.Is(err, conn.ErrConnClosed) {
			t.Errorf("apparatus: the engine's query says %v on the torn down conn, want ErrConnClosed", err)
		}
		if err := sw.Flush(s); err != nil {
			t.Errorf("Flush before Detach on a torn down conn: %v, want nil (only the next Write reports it)", err)
		}
		err := sw.Write(s, []byte("two"))
		if !errors.Is(err, conn.ErrConnClosed) || !errors.Is(err, net.ErrClosed) {
			t.Errorf("Write on a torn down conn: %v, want ErrConnClosed wrapping net.ErrClosed", err)
		}
		if err := sw.Flush(s); !errors.Is(err, conn.ErrConnClosed) {
			t.Errorf("Flush after the Write reported it: %v, want the latched ErrConnClosed", err)
		}
	})
}

// A refusal the engine's query made on a Write is latched, and the Flush after
// it returns it, before Detach, as the godoc says.
func TestFlushBeforeDetachReturnsTheLatchedRefusal1583(t *testing.T) {
	serve1583(t, func(cs *connState, s *stream.Stream, sw stream.Streamer) {
		if err := sw.WriteHeader(s, 200, nil); err != nil {
			t.Errorf("WriteHeader: %v", err)
		}
		if err := sw.Flush(s); err != nil {
			t.Errorf("Flush on a healthy conn: %v", err)
		}
		cs.writeRefused = true // the response is over the engine's limit
		if err := sw.Flush(s); err != nil {
			t.Errorf("Flush before any call has latched the refusal: %v, want nil", err)
		}
		if err := sw.Write(s, []byte("x")); !errors.Is(err, conn.ErrWriteRefused) {
			t.Errorf("Write over the limit: %v, want ErrWriteRefused", err)
		}
		if err := sw.Flush(s); !errors.Is(err, conn.ErrWriteRefused) {
			t.Errorf("Flush after the refusal: %v, want the latched ErrWriteRefused", err)
		}
	})
}
