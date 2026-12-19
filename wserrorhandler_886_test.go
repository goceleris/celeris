package celeris_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// celeris#886 item 1: the godoc of Context.SetWSErrorHandler says the std
// engine and HTTP/2 streams have no hook, so the handler is never called there.
// A request that registers a handler and then loses its peer is the case that
// would call it on an engine that had one: the context ends with the peer (the
// handler sees that), and the handler must still not have been called.

// neverCalled886 starts a server on eng and protocol p, sends a request whose
// handler registers a SetWSErrorHandler function, ends the request from the
// client side (a reset on HTTP/1.1, a cancelled request on h2c) and returns how
// often the function was called after the handler saw its context end.
func neverCalled886(t *testing.T, eng celeris.EngineType, p celeris.Protocol) int32 {
	t.Helper()
	var calls atomic.Int32
	started := make(chan struct{})
	ended := make(chan struct{})
	s := celeris.New(celeris.Config{Engine: eng, Protocol: p, Addr: "127.0.0.1:0", ShutdownTimeout: 300 * time.Millisecond})
	r := s.GET("/e", func(c *celeris.Context) error {
		c.SetWSErrorHandler(func(error) { calls.Add(1) })
		gone := make(chan struct{})
		var goneOnce sync.Once
		c.SetWSDetachClose(func() { goneOnce.Do(func() { close(gone) }) })
		close(started)
		// The peer leaving ends the request context of an HTTP/2 stream, and
		// runs the detach-close function of an HTTP/1 request on std (its
		// context is context.Background() on every engine).
		select {
		case <-c.Context().Done():
			close(ended)
		case <-gone:
			close(ended)
		case <-time.After(10 * time.Second):
		}
		return nil
	})
	r.Async() // a handler that waits must not hold a native engine's loop thread
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.StartWithContext(ctx) }()
	var addr string
	for range 600 {
		if a := s.Addr(); a != nil {
			addr = a.String()
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if addr == "" {
		t.Fatal("no listener")
	}
	if p == celeris.HTTP1 {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Write([]byte("GET /e HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
			t.Fatal(err)
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("the handler did not start")
		}
		_ = conn.(*net.TCPConn).SetLinger(0)
		_ = conn.Close()
	} else {
		tr := &http.Transport{}
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetUnencryptedHTTP2(true)
		defer tr.CloseIdleConnections()
		rctx, rcancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(rctx, http.MethodGet, "http://"+addr+"/e", nil)
		go func() {
			if resp, err := (&http.Client{Transport: tr}).Do(req); err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("the handler did not start")
		}
		rcancel()
		go func() { // the cancelled request leaves the conn idle: close it
			for {
				select {
				case <-ended:
					return
				case <-time.After(50 * time.Millisecond):
					tr.CloseIdleConnections()
				}
			}
		}()
	}
	select {
	case <-ended:
	case <-time.After(8 * time.Second):
		t.Fatal("the handler did not see the peer go, so the case did not happen")
	}
	time.Sleep(200 * time.Millisecond)
	return calls.Load()
}

func TestSetWSErrorHandlerNeverCalledOnStd886(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    celeris.Protocol
	}{{"h1", celeris.HTTP1}, {"h2c", celeris.H2C}} {
		t.Run(tc.name, func(t *testing.T) {
			if n := neverCalled886(t, celeris.Std, tc.p); n != 0 {
				t.Errorf("the std engine called the SetWSErrorHandler function %d times: the godoc says it never does", n)
			}
		})
	}
}
