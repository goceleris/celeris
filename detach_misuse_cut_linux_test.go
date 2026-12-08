//go:build linux

package celeris_test

// A write that a goroutine is parked in when the handler returns (the client
// reads nothing) is misuse: the handler's return cuts it at once, so neither the
// return nor Shutdown waits for that client, for any WriteTimeout. The write
// returns an error, the calls after it return celeris.ErrStreamEnded, and the
// client of that stream sees a truncated body.

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

func TestHandlerReturnCutsAParkedWrite(t *testing.T) {
	for _, proto := range []string{"h1", "h2c"} {
		for _, wt := range []time.Duration{-1, 2 * time.Second} {
			for _, detach := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s/WriteTimeout=%v/detached=%v", proto, wt, detach), func(t *testing.T) {
					cutProbe(t, proto, wt, detach)
				})
			}
		}
	}
}

func cutProbe(t *testing.T, proto string, wt time.Duration, detach bool) {
	p := celeris.HTTP1
	if proto == "h2c" {
		p = celeris.H2C
	}
	s := celeris.New(celeris.Config{Engine: celeris.Std, Protocol: p, Addr: "127.0.0.1:0", WriteTimeout: wt, ShutdownTimeout: 5 * time.Second})
	var retAt atomic.Int64
	type res struct {
		err  error
		at   time.Time
		next error // a call after the cut
	}
	wres := make(chan res, 1)
	s.GET("/s", func(c *celeris.Context) error {
		done := func() {}
		if detach {
			done = c.Detach()
		}
		sw := c.StreamWriter()
		_ = sw.WriteHeader(200, [][2]string{{"content-type", "application/octet-stream"}})
		_ = sw.Flush()
		go func() {
			defer done()
			chunk := make([]byte, 1<<20)
			var err error
			func() {
				defer func() {
					if r := recover(); r != nil {
						err = fmt.Errorf("PANIC: %v", r)
					}
				}()
				for err == nil {
					_, err = sw.Write(chunk)
				}
			}()
			at := time.Now()
			// the handler has returned by now: later calls get ErrStreamEnded (a
			// call that slips in between the cut and the mark gets the cut's
			// own error)
			time.Sleep(200 * time.Millisecond)
			_, next := sw.Write([]byte("x"))
			wres <- res{err: err, at: at, next: next}
		}()
		time.Sleep(300 * time.Millisecond) // the writes park
		retAt.Store(time.Now().UnixNano())
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.StartWithContext(ctx) }()
	var addr string
	for range 400 {
		if a := s.Addr(); a != nil {
			addr = a.String()
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if addr == "" {
		t.Fatal("no listener")
	}

	// readRest reads the response after the cut and reports whether it ended
	// whole.
	var readRest func() (whole bool, err error)
	if proto == "h1" {
		// a small receive buffer, set BEFORE connect (after connect it throttles
		// the client to about 40 KB/s whatever the server does)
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
		_, _ = br.ReadString('\n') // the status line; then nothing is read
		readRest = func() (bool, error) {
			_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
			var tail []byte
			buf := make([]byte, 64<<10)
			for {
				n, err := br.Read(buf)
				tail = append(tail, buf[:n]...)
				if len(tail) > 16 {
					tail = tail[len(tail)-16:]
				}
				if err != nil {
					// the last chunk of a whole chunked body is "0\r\n\r\n"
					return strings.HasSuffix(string(tail), "\r\n0\r\n\r\n"), err
				}
			}
		}
	} else {
		tr := &http.Transport{}
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetUnencryptedHTTP2(true)
		defer tr.CloseIdleConnections()
		resp, err := (&http.Client{Transport: tr}).Get("http://" + addr + "/s") // the client grants no window
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		readRest = func() (bool, error) {
			_, err := io.Copy(io.Discard, resp.Body)
			return err == nil, err
		}
	}

	for retAt.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	ret := time.Unix(0, retAt.Load())
	var r res
	select {
	case r = <-wres:
	case <-time.After(3 * time.Second):
		t.Fatal("the write that was parked when the handler returned was not cut within 3 s")
	}
	// The write ends because the handler returned and cut it: after the return
	// and within 500 ms of it. (With WriteTimeout 2 s net/http's own deadline
	// would end it too, but only 1.7 s after the return.)
	if r.at.Before(ret) {
		t.Errorf("the parked write ended %v BEFORE the handler returned: something other than the cut ended it (%v)", ret.Sub(r.at), r.err)
	}
	if d := r.at.Sub(ret); d > 500*time.Millisecond {
		t.Errorf("the parked write returned %v after the handler returned, want the cut within 500 ms", d)
	}
	if r.err == nil || strings.HasPrefix(r.err.Error(), "PANIC") {
		t.Errorf("the parked write returned %v, want an error", r.err)
	}
	if !errors.Is(r.next, celeris.ErrStreamEnded) {
		t.Errorf("a call after the cut returned %v, want ErrStreamEnded", r.next)
	}
	t0 := time.Now()
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = s.Shutdown(sctx)
	scancel()
	if d := time.Since(t0); d > 2*time.Second {
		t.Errorf("Shutdown took %v with a misuse write that was cut", d)
	}
	whole, err := readRest()
	if whole {
		t.Errorf("the client of the stream whose write was cut got a whole body (err=%v)", err)
	}
}
