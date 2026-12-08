//go:build linux

package celeris_test

// The legitimate order on std: the handler takes its StreamWriter, starts a
// goroutine that writes, and THEN calls Detach (and waits for the goroutine, as
// std requires). Detach must not wait for a write the goroutine is parked in,
// and must still clear the write deadline net/http armed (celeris#855): the
// stream completes whatever the WriteTimeout, as it did before the writer guard.
//
// The client reads nothing for 3 s, so the write parks. With WriteTimeout 1 s a
// Detach that leaves the deadline armed under the parked write cuts it
// ("i/o timeout"); with -1 a Detach that waits for the write blocks until the
// client reads.
//
// On the native engines this order is not the documented one (the goroutine
// must start after Detach); the test runs it there too and logs what happens, so
// that the behaviour is stated, not assumed.

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

func TestDetachAfterTakingTheWriterWhileAWriteIsParked(t *testing.T) {
	type tc struct {
		name  string
		eng   celeris.EngineType
		proto celeris.Protocol
		h2c   bool
		std   bool
	}
	cases := []tc{
		{"std/h1", celeris.Std, celeris.HTTP1, false, true},
		{"std/h2c", celeris.Std, celeris.H2C, true, true},
		{"epoll/h1", celeris.Epoll, celeris.HTTP1, false, false},
		{"iouring/h1", celeris.IOUring, celeris.HTTP1, false, false},
		{"adaptive/h1", celeris.Adaptive, celeris.HTTP1, false, false},
	}
	for _, c := range cases {
		for _, wt := range []time.Duration{-1, time.Second} {
			t.Run(fmt.Sprintf("%s/WriteTimeout=%v", c.name, wt), func(t *testing.T) {
				detachAfterWriter(t, c.eng, c.proto, c.h2c, c.std, wt)
			})
		}
	}
}

func detachAfterWriter(t *testing.T, eng celeris.EngineType, proto celeris.Protocol, h2c, isStd bool, wt time.Duration) {
	if !isStd && detachRaceOn {
		// Not the documented order there: the race detector reports the engine's
		// own write hook against the goroutine's write. The behaviour is logged by
		// the run without -race.
		t.Skip("native engines: unsupported order, racy by design; see the run without -race")
	}
	const chunks = 12 // MiB: more than a client's receive window, so the write parks
	cfg := celeris.Config{Engine: eng, Protocol: proto, Addr: "127.0.0.1:0", WriteTimeout: wt, ShutdownTimeout: 3 * time.Second}
	if !isStd {
		cfg.Workers = 2
		cfg.AsyncHandlers = true
	}
	s := celeris.New(cfg)
	type out struct {
		detachDur time.Duration
		wrote     int
		werr      error
		panicked  any
	}
	res := make(chan out, 1)
	s.GET("/s", func(c *celeris.Context) error {
		sw := c.StreamWriter()
		_ = sw.WriteHeader(200, [][2]string{{"content-type", "application/octet-stream"}})
		_ = sw.Flush()
		type wr struct {
			n     int
			err   error
			panic any
		}
		wdone := make(chan wr, 1)
		go func() {
			var w wr
			defer func() {
				if r := recover(); r != nil {
					w.panic = r
				}
				wdone <- w
			}()
			chunk := make([]byte, 1<<20)
			for k := 0; k < chunks && w.err == nil; k++ {
				_, w.err = sw.Write(chunk)
				if w.err == nil {
					w.n += len(chunk)
				}
			}
			if w.err == nil {
				w.err = sw.Flush()
			}
		}()
		time.Sleep(300 * time.Millisecond) // the write parks (std) or queues (native)
		t0 := time.Now()
		done := c.Detach()
		dd := time.Since(t0)
		var w wr
		select {
		case w = <-wdone:
		case <-time.After(15 * time.Second):
			w = wr{-1, fmt.Errorf("writer still parked at 15 s"), nil}
		}
		if w.err == nil {
			_ = sw.Close()
		}
		done()
		res <- out{dd, w.n, w.err, w.panic}
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sdone := make(chan error, 1)
	go func() { sdone <- s.StartWithContext(ctx) }()
	var addr string
	for range 600 {
		select {
		case err := <-sdone:
			t.Skipf("engine %v did not start here: %v", eng, err)
		default:
		}
		if a := s.Addr(); a != nil {
			addr = a.String()
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if addr == "" {
		t.Fatal("no listener")
	}

	var got int64
	var rerr error
	if !h2c {
		// a small receive buffer, set BEFORE connect (6 Dec rule)
		d := net.Dialer{Control: func(_, _ string, rc syscall.RawConn) error {
			return rc.Control(func(fd uintptr) { _ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096) })
		}}
		conn, err := d.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.Write([]byte("GET /s HTTP/1.1\r\nHost: x\r\n\r\n"))
		br := bufio.NewReader(conn)
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second) // reads nothing for 3 s
		_ = conn.SetReadDeadline(time.Now().Add(15 * time.Second))
		// the body only: what the handler wrote, not the chunk framing, and no
		// wait for a connection that the engine keeps open
		got, rerr = io.CopyN(io.Discard, resp.Body, int64(chunks<<20))
	} else {
		tr := &http.Transport{}
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetUnencryptedHTTP2(true)
		defer tr.CloseIdleConnections()
		resp, err := (&http.Client{Transport: tr, Timeout: 25 * time.Second}).Get("http://" + addr + "/s")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Second)
		got, rerr = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	var o out
	select {
	case o = <-res:
	case <-time.After(20 * time.Second):
		t.Fatal("handler did not finish")
	}
	t.Logf("%v h2c=%v WriteTimeout=%v: Detach took %v; writer wrote %d MiB err=%v panic=%v; client read %d bytes err=%v",
		eng, h2c, wt, o.detachDur.Round(time.Millisecond), o.wrote>>20, o.werr, o.panicked, got, rerr)
	if o.panicked != nil {
		t.Errorf("the writer's goroutine panicked: %v", o.panicked)
	}
	if !isStd {
		return // the documented order is Detach first: behaviour logged above, no assertion
	}
	if o.detachDur > 300*time.Millisecond {
		t.Errorf("Detach took %v while a write was parked: it must not wait for it", o.detachDur)
	}
	if o.werr != nil || o.wrote != chunks<<20 {
		t.Errorf("the write did not complete: wrote %d of %d, err=%v (Detach must clear the write deadline under a parked write)", o.wrote, chunks<<20, o.werr)
	}
	if got < int64(chunks<<20) {
		t.Errorf("the client read %d bytes, want at least %d (err=%v)", got, chunks<<20, rerr)
	}
}
