package celeris

import (
	"bytes"
	"context"
	"encoding/binary"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/conn"
)

// celeris#1577 through the real Context, StreamWriter and Detach, with the
// engine's part modelled (on every OS, no sockets): the handler takes its
// StreamWriter, starts a goroutine that writes numbered records flat out, and
// calls Detach, whose OnDetach does what the native engines' do: swap the write
// hook (an unlocked append before, a locked one after, both into one send
// buffer) and the error query in one H1State.SwapStreamHooks. A stale call of the
// old hook beside the guarded one would lose or repeat records and is reported by
// the race detector; the engine tests of the root package (linux) do this
// against the real engines.
func TestDetachWhileTheStreamWriterGoroutineWrites1577(t *testing.T) {
	for range 5 {
		detachRig1577(t)
	}
}

func detachRig1577(t *testing.T) {
	t.Helper()
	var mu sync.Mutex
	var buf []byte
	pre := func(b []byte) { buf = append(buf, b...) } // the engine's pre-Detach hook: no lock
	guarded := func(b []byte) {                        // after Detach: under the connection's lock
		mu.Lock()
		buf = append(buf, b...)
		mu.Unlock()
	}

	state := conn.NewH1State()
	state.OnDetach = func() {
		state.SwapStreamHooks(guarded, nil, true)
		state.Detached.Store(true)
	}
	var writes, preDetach, postDetach atomic.Int64
	handled := make(chan struct{})
	srv := New(Config{})
	srv.GET("/s", func(c *Context) error {
		defer close(handled)
		sw := c.StreamWriter()
		if err := sw.WriteHeader(200, nil); err != nil {
			return err
		}
		var stop atomic.Bool
		var detached atomic.Bool
		wdone := make(chan error, 1)
		go func() {
			var rec [8]byte
			for i := uint64(0); !stop.Load(); i++ {
				binary.BigEndian.PutUint64(rec[:], i)
				if _, err := sw.Write(rec[:]); err != nil {
					wdone <- err
					return
				}
				writes.Add(1)
				if detached.Load() {
					postDetach.Add(1)
				} else {
					preDetach.Add(1)
				}
			}
			wdone <- nil
		}()
		for writes.Load() < 200 {
			runtime.Gosched()
		}
		done := c.Detach()
		detached.Store(true)
		for post := writes.Load() + 500; writes.Load() < post; {
			runtime.Gosched()
		}
		stop.Store(true)
		if err := <-wdone; err != nil {
			t.Errorf("a write failed: %v", err)
		}
		_ = sw.Close()
		done()
		return nil
	})

	errc := make(chan error, 1)
	go func() {
		errc <- conn.ProcessH1(context.Background(), []byte("GET /s HTTP/1.1\r\nHost: x\r\n\r\n"), state,
			&routerAdapter{server: srv}, pre)
	}()
	select {
	case err := <-errc:
		if err != nil {
			t.Fatalf("ProcessH1: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the handler did not finish in 30 s")
	}
	<-handled

	mu.Lock()
	out := append([]byte(nil), buf...)
	mu.Unlock()
	head := bytes.Index(out, []byte("\r\n\r\n"))
	if head < 0 {
		t.Fatalf("no response head in %.60q", out)
	}
	out = out[head+4:]
	var want uint64
	for len(out) >= 5 && string(out[:3]) == "8\r\n" {
		if len(out) < 13 {
			t.Fatalf("a chunk is cut after %d records", want)
		}
		if got := binary.BigEndian.Uint64(out[3:11]); got != want {
			t.Fatalf("record %d arrived where record %d belongs (lost or repeated bytes)", got, want)
		}
		want++
		out = out[13:]
	}
	if string(out) != "0\r\n\r\n" {
		t.Fatalf("the stream does not end with the last chunk after %d records: %.30q", want, out)
	}
	if int64(want) != writes.Load() {
		t.Fatalf("%d records came out, the goroutine wrote %d", want, writes.Load())
	}
	if preDetach.Load() == 0 || postDetach.Load() == 0 {
		t.Errorf("the writes did not straddle Detach: %d before, %d after", preDetach.Load(), postDetach.Load())
	}
}
