package websocket

import (
	"bytes"
	"compress/flate"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// NextWriter builds one message from several writes, each its own frame, so
// only one writer may be open at a time: a second writer would put its
// fragments between the first message's fragments, which RFC 6455 section
// 5.4 forbids. A second NextWriter while one is open returns an error, as
// WriteMessage does; control frames keep going out between the fragments.
func TestNextWriterWhileOpenReturnsError(t *testing.T) {
	type result struct {
		secondErr    error
		secondNil    bool
		msgErr       error
		prepErr      error
		pingErr      error
		afterErr     error
		afterWriteOK bool
	}
	res := make(chan result, 1)
	addr, shutdown := startServer(t, Config{Handler: func(c *Conn) {
		var r result
		defer func() { res <- r }()
		w1, err := c.NextWriter(TextMessage)
		if err != nil {
			r.secondErr = err
			return
		}
		w2, err2 := c.NextWriter(BinaryMessage)
		r.secondErr = err2
		r.secondNil = w2 == nil
		r.msgErr = c.WriteMessage(TextMessage, []byte("whole"))
		pm, _ := NewPreparedMessage(TextMessage, []byte("prepared"))
		r.prepErr = c.WritePreparedMessage(pm)
		_, _ = w1.Write([]byte("aaa"))
		r.pingErr = c.WritePing([]byte("p")) // control frames go out between fragments
		_, _ = w1.Write([]byte("bbb"))
		_ = w1.Close()
		// The writer is closed: the next one is allowed.
		w3, err3 := c.NextWriter(TextMessage)
		r.afterErr = err3
		if err3 == nil {
			_, werr := w3.Write([]byte("ccc"))
			r.afterWriteOK = werr == nil
			_ = w3.Close()
		}
	}})
	defer shutdown()
	cl := dialRaw(t, addr)
	defer cl.close()
	cl.upgrade(t, "/ws")

	type frame struct {
		fin bool
		op  Opcode
		p   string
	}
	var got []frame
	// aaa, ping, bbb, final, ccc, final.
	for i := 0; i < 6; i++ {
		fin, op, p := cl.readServerFrame(t)
		got = append(got, frame{fin, op, string(p)})
	}
	want := []frame{
		{false, OpText, "aaa"},
		{true, OpPing, "p"},
		{false, OpContinuation, "bbb"},
		{true, OpContinuation, ""},
		{false, OpText, "ccc"},
		{true, OpContinuation, ""},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("frame %d = %+v, want %+v (all: %+v)", i, got[i], want[i], got)
		}
	}
	r := <-res
	if r.secondErr == nil || !r.secondNil {
		t.Errorf("second NextWriter while one is open: err=%v writerNil=%v, want an error and no writer", r.secondErr, r.secondNil)
	}
	if r.msgErr == nil {
		t.Error("WriteMessage while NextWriter is open returned nil, want an error")
	}
	if r.prepErr == nil {
		t.Error("WritePreparedMessage while NextWriter is open returned nil, want an error")
	}
	if r.pingErr != nil {
		t.Errorf("WritePing while NextWriter is open: %v, want nil", r.pingErr)
	}
	if r.afterErr != nil || !r.afterWriteOK {
		t.Errorf("NextWriter after Close: err=%v writeOK=%v, want ok", r.afterErr, r.afterWriteOK)
	}
}

// Two goroutines that each build messages with NextWriter at the same time:
// the wire never carries a data frame inside another message's fragments.
func TestNextWriterTwoGoroutinesNeverInterleave(t *testing.T) {
	const perGoroutine = 40
	const chunks = 8
	done := make(chan struct{})
	addr, shutdown := startServer(t, Config{Handler: func(c *Conn) {
		defer close(done)
		var wg sync.WaitGroup
		for _, tag := range []byte{'A', 'B'} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for sent := 0; sent < perGoroutine; {
					w, err := c.NextWriter(BinaryMessage)
					if err != nil {
						runtime.Gosched() // another goroutine holds a writer open: try again
						continue
					}
					for k := 0; k < chunks; k++ {
						_, _ = w.Write(bytes.Repeat([]byte{tag}, 100+k))
					}
					_ = w.Close()
					sent++
				}
			}()
		}
		wg.Wait()
	}})
	defer shutdown()
	cl := dialRaw(t, addr)
	defer cl.close()
	cl.upgrade(t, "/ws")

	inMsg := false
	var tag byte
	complete := 0
	for complete < 2*perGoroutine {
		fin, op, p := cl.readServerFrame(t)
		switch op {
		case OpContinuation:
			if !inMsg {
				t.Fatalf("continuation frame outside a message after %d messages", complete)
			}
		case OpBinary:
			if inMsg {
				t.Fatalf("new message started inside an open one (interleaved writers) after %d messages", complete)
			}
			inMsg = true
			tag = p[0]
		default:
			t.Fatalf("unexpected opcode %v", op)
		}
		for _, b := range p {
			if b != tag {
				t.Fatalf("fragment of message %c carries byte %c (interleaved writers)", tag, b)
			}
		}
		if fin {
			inMsg = false
			complete++
		}
	}
	<-done
}

// WriteMessage in one goroutine next to NextWriter messages in another: a
// whole data frame never lands between the fragments of an open message.
func TestWriteMessageNeverInsideOpenNextWriter(t *testing.T) {
	for _, compress := range []bool{false, true} {
		name := "plain"
		if compress {
			name = "compress"
		}
		t.Run(name, func(t *testing.T) {
			const wholeMsgs = 3000
			const streamMsgs = 300
			const chunks = 6
			var chunk [3000]byte // incompressible enough to leave more than one frame when compressed
			for i := range chunk {
				chunk[i] = byte(i*131 + i>>3)
			}
			done := make(chan struct{})
			addr, shutdown := startServer(t, Config{EnableCompression: compress, Handler: func(c *Conn) {
				defer close(done)
				var wg sync.WaitGroup
				wg.Add(2)
				go func() {
					defer wg.Done()
					for sent := 0; sent < wholeMsgs; {
						if err := c.WriteMessage(TextMessage, []byte("whole")); err != nil {
							runtime.Gosched() // a writer is open: try again
							continue
						}
						sent++
					}
				}()
				go func() {
					defer wg.Done()
					for sent := 0; sent < streamMsgs; {
						w, err := c.NextWriter(BinaryMessage)
						if err != nil {
							runtime.Gosched()
							continue
						}
						for k := 0; k < chunks; k++ {
							_, _ = w.Write(chunk[:])
							runtime.Gosched()
						}
						_ = w.Close()
						sent++
					}
				}()
				wg.Wait()
			}})
			defer shutdown()
			cl := dialRaw(t, addr)
			defer cl.close()
			if compress {
				cl.upgradeWithCompression(t, "/ws")
			} else {
				cl.upgrade(t, "/ws")
			}
			inMsg := false
			whole, stream := 0, 0
			for whole < wholeMsgs || stream < streamMsgs {
				fin, op, _ := cl.readServerFrame(t)
				switch op {
				case OpContinuation:
					if !inMsg {
						t.Fatalf("continuation outside a message (%d whole, %d streamed so far)", whole, stream)
					}
				case OpBinary:
					if inMsg {
						t.Fatalf("streamed message started inside an open one (%d whole, %d streamed so far)", whole, stream)
					}
					inMsg = true
				case OpText:
					if inMsg {
						t.Fatalf("whole message inside an open streamed one (%d whole, %d streamed so far)", whole, stream)
					}
					whole++
					continue
				default:
					t.Fatalf("unexpected opcode %v", op)
				}
				if fin {
					inMsg = false
					stream++
				}
			}
			<-done
		})
	}
}

// Closing a NextWriter writer twice (`defer w.Close()` next to an explicit
// Close) sends the final frame once and leaves another writer's claim alone.
func TestNextWriterSecondCloseDoesNothing(t *testing.T) {
	for _, compress := range []bool{false, true} {
		name := "plain"
		if compress {
			name = "compress"
		}
		t.Run(name, func(t *testing.T) {
			type result struct {
				closeErr1, closeErr2 error
				thirdErr, msgErr     error
				secondOK             bool
			}
			res := make(chan result, 1)
			handler := func(c *Conn) {
				var r result
				defer func() { res <- r }()
				w1, err := c.NextWriter(TextMessage)
				if err != nil {
					return
				}
				_, _ = w1.Write([]byte("a"))
				r.closeErr1 = w1.Close()
				// A second writer claims the connection; the late second Close of
				// the first writer must not release that claim.
				w2, err := c.NextWriter(TextMessage)
				r.secondOK = err == nil
				r.closeErr2 = w1.Close()
				_, third := c.NextWriter(TextMessage)
				r.thirdErr = third
				r.msgErr = c.WriteMessage(BinaryMessage, []byte("z"))
				if w2 != nil {
					_, _ = w2.Write([]byte("b"))
					_ = w2.Close()
				}
				// The marker: a binary message after everything above.
				_ = c.WriteMessage(BinaryMessage, []byte("marker"))
			}
			cfg := Config{Handler: handler, EnableCompression: compress}
			addr, shutdown := startServer(t, cfg)
			defer shutdown()
			cl := dialRaw(t, addr)
			defer cl.close()
			if compress {
				cl.upgradeWithCompression(t, "/ws")
			} else {
				cl.upgrade(t, "/ws")
			}
			var ops []string
			for {
				fin, op, p := cl.readServerFrame(t)
				ops = append(ops, fmt.Sprintf("%v/fin=%v/%d", op, fin, len(p)))
				if op == OpBinary && string(p) == "marker" {
					break
				}
				if len(ops) > 20 {
					t.Fatalf("no marker after %v", ops)
				}
			}
			// Plain: a (text, not final), final continuation of w1, b (text, not
			// final), final continuation of w2, marker. Compressed: one frame per
			// writer.
			want := 5
			if compress {
				want = 3
			}
			if len(ops) != want {
				t.Errorf("frames on the wire = %v, want %d (a second Close must send nothing)", ops, want)
			}
			r := <-res
			if !r.secondOK || r.closeErr1 != nil || r.closeErr2 != nil {
				t.Errorf("second writer ok=%v, Close errors %v and %v, want ok and nil", r.secondOK, r.closeErr1, r.closeErr2)
			}
			if r.thirdErr == nil {
				t.Error("NextWriter accepted after the first writer's second Close: the second writer's claim was released")
			}
			if r.msgErr == nil {
				t.Error("WriteMessage accepted after the first writer's second Close while the second writer is open")
			}
		})
	}
}

// Write after Close on a NextWriter writer returns an error and sends
// nothing: the frame would land inside the next writer's message (plain), or
// go into a compressor that Close returned to the pool and that another
// writer may now hold (compressed).
func TestNextWriterWriteAfterCloseFails(t *testing.T) {
	for _, compress := range []bool{false, true} {
		name := "plain"
		if compress {
			name = "compress"
		}
		t.Run(name, func(t *testing.T) {
			errCh := make(chan error, 1)
			handler := func(c *Conn) {
				w1, err := c.NextWriter(TextMessage)
				if err != nil {
					errCh <- err
					return
				}
				_, _ = w1.Write([]byte("a"))
				_ = w1.Close()
				w2, err := c.NextWriter(BinaryMessage)
				if err != nil {
					errCh <- err
					return
				}
				_, _ = w2.Write([]byte("b1"))
				n, werr := w1.Write([]byte("STRAY"))
				if werr == nil || n != 0 {
					werr = fmt.Errorf("Write after Close returned (%d, %v), want (0, error)", n, werr)
				} else if !errors.Is(werr, io.ErrClosedPipe) {
					werr = fmt.Errorf("Write after Close returned %v, want io.ErrClosedPipe", werr)
				} else {
					werr = nil
				}
				errCh <- werr
				_, _ = w2.Write([]byte("b2"))
				_ = w2.Close()
				_ = c.WriteMessage(BinaryMessage, []byte("marker"))
			}
			addr, shutdown := startServer(t, Config{Handler: handler, EnableCompression: compress})
			defer shutdown()
			cl := dialRaw(t, addr)
			defer cl.close()
			if compress {
				cl.upgradeWithCompression(t, "/ws")
			} else {
				cl.upgrade(t, "/ws")
			}
			var ops []string
			for {
				fin, op, p := cl.readServerFrame(t)
				ops = append(ops, fmt.Sprintf("%v/fin=%v/%q", op, fin, p))
				if op == OpBinary && string(p) == "marker" {
					break
				}
				if len(ops) > 20 {
					t.Fatalf("no marker after %v", ops)
				}
			}
			if err := <-errCh; err != nil {
				t.Error(err)
			}
			for _, o := range ops {
				if strings.Contains(o, "STRAY") {
					t.Errorf("a frame written after Close is on the wire: %v", ops)
				}
			}
		})
	}
}

// A Write on a closed compressed writer touches nothing: Close returned the
// flate writer to a pool shared by all connections, so a Write after Close
// must not reach the compressor another connection's writer now holds.
// Connection A closes a compressed writer and then keeps writing to it;
// connection B streams a message through a writer from the same pool. B's
// message must arrive intact, and under -race there is no data race.
func TestClosedCompressedWriterDoesNotTouchOtherConnection(t *testing.T) {
	const rounds = 200
	var chunk [1500]byte
	for i := range chunk {
		chunk[i] = byte(i*7 + i>>2)
	}
	var arrivals atomic.Int32
	closedA := make(chan struct{})
	openB := make(chan struct{})
	doneA := make(chan error, 1)
	addr, shutdown := startServer(t, Config{EnableCompression: true, Handler: func(c *Conn) {
		if arrivals.Add(1) == 1 { // connection A
			w, err := c.NextWriter(TextMessage)
			if err != nil {
				doneA <- err
				return
			}
			_, _ = w.Write([]byte("a"))
			_ = w.Close()
			close(closedA)
			<-openB
			var bad error
			for i := 0; i < rounds*20; i++ {
				if n, err := w.Write(chunk[:]); err == nil || n != 0 {
					bad = fmt.Errorf("Write after Close returned (%d, %v), want (0, error)", n, err)
					break
				}
			}
			doneA <- bad
			return
		}
		<-closedA // connection B
		w, err := c.NextWriter(BinaryMessage)
		if err != nil {
			close(openB)
			return
		}
		close(openB)
		for i := 0; i < rounds; i++ {
			_, _ = w.Write(chunk[:])
			runtime.Gosched()
		}
		_ = w.Close()
	}})
	defer shutdown()

	clA := dialRaw(t, addr)
	defer clA.close()
	clA.upgradeWithCompression(t, "/ws")
	for arrivals.Load() < 1 {
		runtime.Gosched()
	}
	clB := dialRaw(t, addr)
	defer clB.close()
	clB.upgradeWithCompression(t, "/ws")

	// Connection B's message: every frame up to the final one, then inflate.
	var comp bytes.Buffer
	for {
		fin, op, p := clB.readServerFrame(t)
		if op != OpBinary && op != OpContinuation {
			t.Fatalf("unexpected opcode %v", op)
		}
		comp.Write(p)
		if fin {
			break
		}
	}
	comp.Write([]byte{0x00, 0x00, 0xff, 0xff})
	got, err := io.ReadAll(flate.NewReader(&comp))
	// The stream ends at a sync flush, with no final block: EOF there is expected.
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("connection B's message does not inflate: %v", err)
	}
	want := bytes.Repeat(chunk[:], rounds)
	if !bytes.Equal(got, want) {
		t.Errorf("connection B's message is corrupt: %d bytes, want %d", len(got), len(want))
	}
	if err := <-doneA; err != nil {
		t.Error(err)
	}
}
