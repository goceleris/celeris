package celeris_test

// A write that a goroutine makes after its handler returned must not touch the
// response of another connection. net/http puts the response's buffered writer
// back in a pool when the handler returns, and the next response on any
// connection takes it from there: a stale write that reaches it lands in an
// innocent connection's body (or, when it does not fit the buffer, in its
// socket, or in a nil pointer dereference).
//
// Request A takes a StreamWriter, returns, and its goroutine then writes in a
// loop. Request B, on another connection, writes half of its body, waits until
// the stale writes are under way, and writes the rest. B's body must be exactly
// what B wrote. GOMAXPROCS(1) makes the pool hand B the buffer A returned (the
// race build's sync.Pool drops some Puts at random, so under -race an attempt
// proves less; the soak runs 200).

import (
	"context"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

func TestStaleWriteDoesNotReachAnotherConnection(t *testing.T) {
	prev := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(prev)

	half1 := "B-first-half " + strings.Repeat("1", 3000) + "\n"
	half2 := "B-second-half " + strings.Repeat("2", 3000) + "\n"
	want := half1 + half2

	s := celeris.New(celeris.Config{Engine: celeris.Std, Protocol: celeris.HTTP1, Addr: "127.0.0.1:0", ShutdownTimeout: 2 * time.Second})
	var (
		mu       sync.Mutex
		release  chan struct{} // closed once A's response has been read
		staleOn  chan struct{} // closed when A's goroutine has started writing
		stop     chan struct{} // closed when B is done
		staleNil atomic.Int64  // stale calls that returned nil
		stalePan atomic.Int64  // stale calls that panicked
		staleErr atomic.Int64  // stale calls that returned an error
		staleBad atomic.Int64  // an error that is not ErrStreamEnded
	)
	s.GET("/a", func(c *celeris.Context) error {
		mu.Lock()
		rel, on, stp := release, staleOn, stop
		mu.Unlock()
		sw := c.StreamWriter()
		_ = sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}})
		_, _ = sw.Write([]byte("A\n"))
		_ = sw.Flush() // the response is chunked: net/http has no length to refuse a late write by
		go func() {
			<-rel
			close(on)
			junk := []byte(strings.Repeat("STALE-A ", 2000)) // 16 KiB: does not fit a small buffer
			for {
				select {
				case <-stp:
					return
				default:
				}
				for _, p := range [][]byte{[]byte("STALE-A\n"), junk} {
					func() {
						defer func() {
							if recover() != nil {
								stalePan.Add(1)
							}
						}()
						_, err := sw.Write(p)
						if err == nil {
							staleNil.Add(1)
						} else {
							staleErr.Add(1)
							if !errors.Is(err, celeris.ErrStreamEnded) {
								staleBad.Add(1)
							}
						}
						_ = sw.Flush()
					}()
				}
				time.Sleep(50 * time.Microsecond)
			}
		}()
		return nil
	})
	s.GET("/b", func(c *celeris.Context) error {
		mu.Lock()
		on := staleOn
		mu.Unlock()
		sw := c.StreamWriter()
		_ = sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}})
		_, _ = sw.Write([]byte(half1))
		_ = sw.Flush()
		select {
		case <-on:
		case <-time.After(3 * time.Second):
		}
		time.Sleep(3 * time.Millisecond) // the stale writes get a few turns
		_, _ = sw.Write([]byte(half2))
		return nil
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.StartWithContext(ctx) }()
	var addr string
	for range 1000 {
		if a := s.Addr(); a != nil {
			addr = a.String()
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if addr == "" {
		t.Fatal("no listener")
	}
	get := func(path string) (string, error) {
		// a fresh connection per request, closed after it
		cl := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
		resp, err := cl.Get("http://" + addr + path)
		if err != nil {
			return "", err
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		return string(b), err
	}

	attempts := ddmRuns()
	damaged := 0
	for n := 0; n < attempts; n++ {
		mu.Lock()
		release, staleOn, stop = make(chan struct{}), make(chan struct{}), make(chan struct{})
		rel, stp := release, stop
		mu.Unlock()
		if _, err := get("/a"); err != nil {
			t.Fatalf("attempt %d: A: %v", n, err)
		}
		close(rel)
		got, err := get("/b")
		close(stp)
		if err != nil || got != want {
			damaged++
			if damaged <= 3 {
				t.Errorf("attempt %d: the innocent response was damaged by a stale write: err=%v, %d bytes (want %d), contains STALE-A: %v",
					n, err, len(got), len(want), strings.Contains(got, "STALE-A"))
			}
		}
		time.Sleep(2 * time.Millisecond) // the stale goroutine sees stop
	}
	t.Logf("%d attempts: %d damaged responses; stale calls: %d refused, %d returned nil, %d panicked, %d with another error",
		attempts, damaged, staleErr.Load(), staleNil.Load(), stalePan.Load(), staleBad.Load())
	if staleNil.Load() != 0 || stalePan.Load() != 0 || staleBad.Load() != 0 {
		t.Errorf("stale calls after the handler returned must return ErrStreamEnded: nil=%d panics=%d other=%d", staleNil.Load(), stalePan.Load(), staleBad.Load())
	}
}
