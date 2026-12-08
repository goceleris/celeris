//go:build linux

package celeris_test

// celeris#1577: the handler takes its StreamWriter, starts a goroutine that
// writes, and then calls Detach. On epoll, io_uring and Adaptive over HTTP/1 the
// goroutine could be inside StreamWriter.Write while Detach switched the
// connection's write hook, error query and chunk scratch: a data race, and a stale
// pre-Detach append beside the guarded one. These tests run that order against
// the real engines, under the race detector in CI, and check the bytes the client
// receives: every record once, in order.
//
//   - HTTP/1, three engines, the handler on the event loop and on the dispatch
//     goroutine (a route marked Async), two shapes: small records written flat
//     out across the Detach (the goroutine is inside Write when Detach runs), and
//     12 MiB written in 1 MiB chunks with Detach called as the first chunk begins.
//   - HTTP/2 (h2c), the same three engines: the 12 MiB shape, with the writer
//     parked on the peer's flow-control window when Detach runs. Stream.OnDetach
//     is installed for HTTP/1 only, so Detach swaps nothing there; the test shows
//     it is also safe.
//
// An engine the kernel cannot run is skipped, or fails under
// CELERIS_REQUIRE_IOURING_WORKERS=1 (the convention of the io_uring tests).

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

type dw1577Engine struct {
	name string
	eng  celeris.EngineType
}

var dw1577Engines = []dw1577Engine{
	{"epoll", celeris.Epoll},
	{"iouring", celeris.IOUring},
	{"adaptive", celeris.Adaptive},
}

// dw1577Start starts a native engine with the routes of the test and returns its
// address.
func dw1577Start(t *testing.T, e dw1577Engine, proto celeris.Protocol, async bool, routes func(*celeris.Server)) string {
	t.Helper()
	cfg := celeris.Config{Engine: e.eng, Protocol: proto, Addr: "127.0.0.1:0", WriteTimeout: -1,
		ShutdownTimeout: 5 * time.Second, Workers: 2, AsyncHandlers: async}
	s := celeris.New(cfg)
	routes(s)
	ctx, cancel := context.WithCancel(context.Background())
	sdone := make(chan error, 1)
	go func() { sdone <- s.StartWithContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-sdone:
		case <-time.After(20 * time.Second):
			t.Error("the server did not stop within 20 s of its context ending")
		}
	})
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-sdone:
			if e.eng == celeris.Epoll {
				t.Fatalf("the epoll engine did not start on linux: %v", err)
			}
			if os.Getenv("CELERIS_REQUIRE_IOURING_WORKERS") == "1" {
				t.Fatalf("%s engine did not start: %v (CELERIS_REQUIRE_IOURING_WORKERS=1 forbids skipping)", e.name, err)
			}
			t.Skipf("%s engine did not start here: %v", e.name, err)
		default:
		}
		if a := s.Addr(); a != nil {
			return a.String()
		}
	}
	t.Fatal("no listener within 15 s")
	return ""
}

const dw1577Rec = 1024 // bytes of one record of the flat-out shape

// dw1577Record is record seq: its number in the first 8 bytes, then a filler that
// depends on it, so that a lost, repeated or shifted byte is found.
func dw1577Record(buf []byte, seq uint64) []byte {
	binary.BigEndian.PutUint64(buf, seq)
	for i := 8; i < len(buf); i++ {
		buf[i] = byte(seq) + byte(i)
	}
	return buf
}

type dw1577Result struct {
	wrote    int64 // records or MiB the writer finished
	werr     error
	panicked any
	detachAt time.Duration
}

func TestDetachWithAWriteInFlightHTTP1Native1577(t *testing.T) {
	for _, e := range dw1577Engines {
		for _, async := range []bool{false, true} {
			for _, shape := range []string{"flat", "12MiB"} {
				name := fmt.Sprintf("%s/h1/async=%v/%s", e.name, async, shape)
				t.Run(name, func(t *testing.T) { dw1577H1(t, e, async, shape) })
			}
		}
	}
}

func dw1577H1(t *testing.T, e dw1577Engine, async bool, shape string) {
	res := make(chan dw1577Result, 1)
	addr := dw1577Start(t, e, celeris.HTTP1, async, func(s *celeris.Server) {
		r := s.GET("/s", func(c *celeris.Context) error {
			sw := c.StreamWriter()
			if err := sw.WriteHeader(200, [][2]string{{"content-type", "application/octet-stream"}}); err != nil {
				return err
			}
			var wrote atomic.Int64
			var stop atomic.Bool
			started := make(chan struct{})
			wdone := make(chan dw1577Result, 1)
			go func() {
				var w dw1577Result
				defer func() {
					if p := recover(); p != nil {
						w.panicked = p
					}
					wdone <- w
				}()
				if shape == "12MiB" {
					chunk := make([]byte, 1<<20)
					close(started)
					for k := range 12 {
						for i := range chunk {
							chunk[i] = byte(k)
						}
						if _, w.werr = sw.Write(chunk); w.werr != nil {
							return
						}
						wrote.Add(1)
					}
					return
				}
				rec := make([]byte, dw1577Rec)
				close(started)
				for seq := uint64(0); !stop.Load(); seq++ {
					if _, w.werr = sw.Write(dw1577Record(rec, seq)); w.werr != nil {
						return
					}
					wrote.Add(1)
				}
			}()
			<-started
			if shape == "flat" {
				// the goroutine is in the middle of its stream when Detach runs
				for dl := time.Now().Add(10 * time.Second); wrote.Load() < 20 && time.Now().Before(dl); {
					runtime.Gosched()
				}
			}
			t0 := time.Now()
			done := c.Detach()
			dd := time.Since(t0)
			if shape == "flat" {
				for post, dl := wrote.Load()+500, time.Now().Add(10*time.Second); wrote.Load() < post && time.Now().Before(dl); {
					runtime.Gosched()
				}
				stop.Store(true)
			}
			var w dw1577Result
			select {
			case w = <-wdone:
			case <-time.After(30 * time.Second):
				w.werr = fmt.Errorf("the writer did not finish in 30 s")
			}
			w.wrote = wrote.Load()
			w.detachAt = dd
			if w.werr == nil {
				_ = sw.Close()
			}
			done()
			res <- w
			return nil
		})
		if async {
			r.Async()
		}
	})

	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(40 * time.Second))
	_, _ = conn.Write([]byte("GET /s HTTP/1.1\r\nHost: x\r\n\r\n"))
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, rerr := io.ReadAll(resp.Body)
	var w dw1577Result
	select {
	case w = <-res:
	case <-time.After(30 * time.Second):
		t.Fatal("the handler did not finish")
	}
	t.Logf("%s: Detach took %v; the writer finished %d writes, err=%v panic=%v; the client read %d bytes err=%v",
		e.name, w.detachAt.Round(time.Microsecond), w.wrote, w.werr, w.panicked, len(body), rerr)
	if w.panicked != nil {
		t.Fatalf("the writer panicked: %v", w.panicked)
	}
	if w.werr != nil {
		t.Fatalf("the writer failed: %v", w.werr)
	}
	if rerr != nil {
		t.Fatalf("the client read failed after %d bytes: %v", len(body), rerr)
	}
	if shape == "12MiB" {
		if len(body) != 12<<20 {
			t.Fatalf("the client read %d bytes, want %d", len(body), 12<<20)
		}
		for k := range 12 {
			if body[k<<20] != byte(k) || body[(k+1)<<20-1] != byte(k) {
				t.Fatalf("chunk %d of the body is not what was written (lost or repeated bytes)", k)
			}
		}
		return
	}
	if len(body) != int(w.wrote)*dw1577Rec {
		t.Fatalf("the client read %d bytes, the writer wrote %d records of %d (lost or repeated bytes)", len(body), w.wrote, dw1577Rec)
	}
	want := make([]byte, dw1577Rec)
	for seq := uint64(0); seq < uint64(w.wrote); seq++ {
		if !bytes.Equal(body[seq*dw1577Rec:(seq+1)*dw1577Rec], dw1577Record(want, seq)) {
			t.Fatalf("record %d is not where it belongs (lost, repeated or torn bytes)", seq)
		}
	}
}

// The same order on native HTTP/2: the writer is parked on the client's
// flow-control window (the client reads nothing for a while) when Detach runs.
func TestDetachAfterTakingTheWriterWhileAWriteIsParkedH2CNative1577(t *testing.T) {
	for _, e := range dw1577Engines {
		t.Run(e.name+"/h2c", func(t *testing.T) { dw1577H2C(t, e) })
	}
}

func dw1577H2C(t *testing.T, e dw1577Engine) {
	const chunks = 12 // MiB: more than the client's windows, so the write parks
	res := make(chan dw1577Result, 1)
	addr := dw1577Start(t, e, celeris.H2C, true, func(s *celeris.Server) {
		s.GET("/s", func(c *celeris.Context) error {
			sw := c.StreamWriter()
			_ = sw.WriteHeader(200, [][2]string{{"content-type", "application/octet-stream"}})
			_ = sw.Flush()
			wdone := make(chan dw1577Result, 1)
			go func() {
				var w dw1577Result
				defer func() {
					if p := recover(); p != nil {
						w.panicked = p
					}
					wdone <- w
				}()
				chunk := make([]byte, 1<<20)
				for k := range chunks {
					for i := range chunk {
						chunk[i] = byte(k)
					}
					if _, w.werr = sw.Write(chunk); w.werr != nil {
						return
					}
					w.wrote++
				}
				w.werr = sw.Flush()
			}()
			time.Sleep(300 * time.Millisecond) // the write is inside Write, parked on the window
			t0 := time.Now()
			done := c.Detach()
			dd := time.Since(t0)
			var w dw1577Result
			select {
			case w = <-wdone:
			case <-time.After(30 * time.Second):
				w.werr = fmt.Errorf("the writer did not finish in 30 s")
			}
			w.detachAt = dd
			if w.werr == nil {
				_ = sw.Close()
			}
			done()
			res <- w
			return nil
		})
	})
	tr := &http.Transport{}
	tr.Protocols = new(http.Protocols)
	tr.Protocols.SetUnencryptedHTTP2(true)
	defer tr.CloseIdleConnections()
	resp, err := (&http.Client{Transport: tr, Timeout: 40 * time.Second}).Get("http://" + addr + "/s")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Second) // reads nothing
	body, rerr := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	var w dw1577Result
	select {
	case w = <-res:
	case <-time.After(30 * time.Second):
		t.Fatal("the handler did not finish")
	}
	t.Logf("%s h2c: Detach took %v; the writer finished %d MiB, err=%v panic=%v; the client read %d bytes err=%v",
		e.name, w.detachAt.Round(time.Millisecond), w.wrote, w.werr, w.panicked, len(body), rerr)
	if w.panicked != nil {
		t.Fatalf("the writer panicked: %v", w.panicked)
	}
	if w.werr != nil || w.wrote != chunks {
		t.Fatalf("the write did not complete: %d of %d MiB, err=%v", w.wrote, chunks, w.werr)
	}
	if rerr != nil || len(body) != chunks<<20 {
		t.Fatalf("the client read %d bytes of %d, err=%v", len(body), chunks<<20, rerr)
	}
	for k := range chunks {
		if body[k<<20] != byte(k) || body[(k+1)<<20-1] != byte(k) {
			t.Fatalf("chunk %d of the body is not what was written", k)
		}
	}
}
