package celeris_test

// A detached StreamWriter that writes or flushes AFTER the server's Shutdown
// must get an error, never a crash. Two shapes:
//
//   - joined: the handler waits for its goroutine (as std requires) and is still
//     running when Shutdown's budget is spent; the engine cuts what is still
//     running, and the goroutine's next write fails;
//   - returned: the handler returned without waiting for its goroutine (a Detach
//     without the EngineSupportsAsyncDetach check), Shutdown completes and net/http
//     closes the connection, and the goroutine then writes to a response net/http
//     has finished (a nil pointer dereference in net/http without the guard).

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

func TestDetachedWriteAfterShutdownReturnsAnError(t *testing.T) {
	for _, proto := range []string{"h1", "h2c"} {
		for _, take := range []string{"taken-first", "detach-first"} {
			for _, shape := range []string{"joined", "returned"} {
				t.Run(proto+"/"+take+"/"+shape, func(t *testing.T) { detachedAfterShutdown(t, proto, take, shape == "joined") })
			}
		}
	}
}

func detachedAfterShutdown(t *testing.T, proto, take string, joined bool) {
	p := celeris.HTTP1
	if proto == "h2c" {
		p = celeris.H2C
	}
	s := celeris.New(celeris.Config{Engine: celeris.Std, Protocol: p, Addr: "127.0.0.1:0", ShutdownTimeout: 300 * time.Millisecond})
	started := make(chan struct{})
	release := make(chan struct{})
	type res struct {
		mu     sync.Mutex
		errs   []error
		nils   int
		panics []any
	}
	var r res
	one := func(fn func() error) {
		defer func() {
			if p := recover(); p != nil {
				r.mu.Lock()
				r.panics = append(r.panics, p)
				r.mu.Unlock()
			}
		}()
		err := fn()
		r.mu.Lock()
		if err != nil {
			r.errs = append(r.errs, err)
		} else {
			r.nils++
		}
		r.mu.Unlock()
	}
	s.GET("/s", func(c *celeris.Context) error {
		var sw *celeris.StreamWriter
		var done func()
		if take == "taken-first" {
			sw = c.StreamWriter()
			done = c.Detach()
		} else {
			done = c.Detach()
			sw = c.StreamWriter()
		}
		_ = sw.WriteHeader(200, [][2]string{{"content-type", "text/event-stream"}})
		_, _ = sw.Write([]byte("data: first\n\n"))
		_ = sw.Flush()
		close(started)
		wdone := make(chan struct{})
		go func() { // the user's goroutine: the panic must not be net/http's to recover
			defer close(wdone)
			<-release
			for i := 0; i < 20; i++ {
				one(func() error { _, err := sw.Write([]byte(strings.Repeat("x", 70<<10))); return err })
				one(func() error { return sw.Flush() })
				time.Sleep(5 * time.Millisecond)
			}
		}()
		if joined {
			<-wdone // std: the handler waits for its writers
			done()
			return nil
		}
		go func() { <-wdone; done() }()
		return nil
	})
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
	if proto == "h1" {
		conn, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.Write([]byte("GET /s HTTP/1.1\r\nHost: x\r\n\r\n"))
		go func() { _, _ = io.Copy(io.Discard, bufio.NewReader(conn)) }()
	} else {
		tr := &http.Transport{}
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetUnencryptedHTTP2(true)
		defer tr.CloseIdleConnections()
		go func() {
			resp, err := (&http.Client{Transport: tr}).Get("http://" + addr + "/s")
			if err == nil {
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
			}
		}()
	}
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not start")
	}
	// Shutdown with the handler still running: its budget is spent.
	budget := 300 * time.Millisecond
	if !joined {
		budget = 5 * time.Second // the handler has returned: Shutdown completes
	}
	sctx, scancel := context.WithTimeout(context.Background(), budget)
	serr := s.Shutdown(sctx)
	scancel()
	t.Logf("Shutdown returned: %v", serr)
	close(release)
	deadline := time.Now().Add(10 * time.Second)
	for {
		r.mu.Lock()
		n := len(r.errs) + r.nils + len(r.panics)
		r.mu.Unlock()
		if n >= 40 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	t.Logf("%s %s joined=%v: %d calls returned an error, %d returned nil, %d panicked; first error: %v", proto, take, joined, len(r.errs), r.nils, len(r.panics), firstErr(r.errs))
	if len(r.panics) > 0 {
		t.Errorf("%d calls after Shutdown panicked: %v", len(r.panics), r.panics[0])
	}
	if len(r.errs) == 0 {
		t.Errorf("no call after Shutdown returned an error")
	}
	for _, err := range r.errs {
		if !joined && !errors.Is(err, celeris.ErrStreamEnded) {
			t.Errorf("a call after the handler returned and Shutdown completed returned %v, want ErrStreamEnded", err)
			break
		}
	}
}

func firstErr(e []error) error {
	if len(e) == 0 {
		return nil
	}
	return e[0]
}
