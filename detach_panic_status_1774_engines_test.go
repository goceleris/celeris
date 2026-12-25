package celeris_test

import (
	"context"
	"net"
	"runtime"
	"strconv"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// celeris#1774 on the real engines: a handler Detaches, hands done() to a
// goroutine, and panics. handlePanic wrote c.statusCode = 500 while the done
// func read it for the metrics snapshot (a race under -race), and the status the
// collector recorded depended on which ran first. The recorded status must be the
// taker's snapshot: the status set before the panic. On std the response ends at
// the handler's return: there the taker has sent nothing, so the client gets the
// 500 of the panic, and 500 is what is recorded.
//
//	go test -race -count=1 -run TestDetachThenPanicOnEngines1774 .
func TestDetachThenPanicOnEngines1774(t *testing.T) {
	type cell struct {
		name string
		eng  celeris.EngineType
		std  bool
	}
	cells := []cell{{"std", celeris.Std, true}}
	if runtime.GOOS == "linux" {
		cells = append(cells,
			cell{"epoll", celeris.Epoll, false},
			cell{"iouring", celeris.IOUring, false},
			cell{"adaptive", celeris.Adaptive, false},
		)
	}
	for _, c := range cells {
		for _, taker := range []struct {
			status     int
			wantErrors uint64
		}{{200, 0}, {503, 1}} {
			t.Run(c.name+"/"+strconv.Itoa(taker.status), func(t *testing.T) {
				want := taker.wantErrors
				if c.std {
					want = 1
				}
				detachPanicOnEngine1774(t, c.eng, c.std, taker.status, want)
			})
		}
	}
}

func detachPanicOnEngine1774(t *testing.T, eng celeris.EngineType, isStd bool, status int, wantErrors uint64) {
	cfg := celeris.Config{Engine: eng, Protocol: celeris.HTTP1, Addr: "127.0.0.1:0", ShutdownTimeout: 3 * time.Second}
	if !isStd {
		cfg.Workers = 2
		cfg.AsyncHandlers = true
	}
	s := celeris.New(cfg)
	s.GET("/d", func(c *celeris.Context) error {
		c.Status(status)
		done := c.Detach()
		go func() {
			// After the panic below: the write handlePanic made (unfixed) has
			// happened, and nothing orders it before this read.
			time.Sleep(150 * time.Millisecond)
			done()
		}()
		panic("panic after Detach")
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
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := conn.Write([]byte("GET /d HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for s.Collector().Snapshot().RequestsTotal < 1 {
		if time.Now().After(deadline) {
			t.Fatal("the request was not recorded within 10 s")
		}
		time.Sleep(5 * time.Millisecond)
	}
	snap := s.Collector().Snapshot()
	if snap.RequestsTotal != 1 || snap.ErrorsTotal != wantErrors {
		t.Errorf("collector: requests=%d errors(5xx)=%d, want 1 and %d for a taker status of %d",
			snap.RequestsTotal, snap.ErrorsTotal, wantErrors, status)
	}
}
