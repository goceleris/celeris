//go:build linux

package celeris

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"
)

// The default engine on Linux is Adaptive, and PauseAccept and ResumeAccept
// work on it: they used to return ErrAcceptControlNotSupported.
func TestPauseAcceptDefaultEngine(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0", Workers: 2, DisableDeferAccept: true})
	s.GET("/ping", func(c *Context) error { return c.String(http.StatusOK, "ok") })
	ctx, cancel := context.WithCancel(context.Background())
	startErr := make(chan error, 1)
	go func() { startErr <- s.StartWithContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer scancel()
		_ = s.Shutdown(sctx)
		select {
		case <-startErr:
		case <-time.After(15 * time.Second):
			t.Error("Start did not return after the shutdown")
		}
	})

	var addr string
	for dl := time.Now().Add(15 * time.Second); addr == ""; time.Sleep(10 * time.Millisecond) {
		if a := s.Addr(); a != nil {
			addr = a.String()
		}
		select {
		case err := <-startErr:
			t.Fatalf("server did not start: %v", err)
		default:
		}
		if time.Now().After(dl) {
			t.Fatal("server did not bind")
		}
	}
	if info := s.EngineInfo(); info == nil || info.Type != Adaptive {
		t.Fatalf("engine = %v, want adaptive (the Linux default)", info)
	}

	get := func(c net.Conn, br *bufio.Reader) error {
		_ = c.SetDeadline(time.Now().Add(2 * time.Second))
		if _, err := c.Write([]byte("GET /ping HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
			return err
		}
		resp, err := http.ReadResponse(br, nil)
		if err != nil {
			return err
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || string(body) != "ok" {
			return errors.New("unexpected response: " + resp.Status + " " + string(body))
		}
		return nil
	}
	fresh := func() error {
		c, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
		if err != nil {
			return err
		}
		defer func() { _ = c.Close() }()
		return get(c, bufio.NewReader(c))
	}
	served := func(when string) {
		t.Helper()
		var err error
		for dl := time.Now().Add(10 * time.Second); time.Now().Before(dl); time.Sleep(25 * time.Millisecond) {
			if err = fresh(); err == nil {
				return
			}
		}
		t.Fatalf("%s: a new connection was not served: %v", when, err)
	}

	served("before the pause")
	open, err := net.DialTimeout("tcp", addr, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = open.Close() }()
	openR := bufio.NewReader(open)
	if err := get(open, openR); err != nil {
		t.Fatalf("keep-alive connection: %v", err)
	}

	if err := s.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept without a pause: %v", err)
	}
	served("after a resume without a pause")

	for i := range 2 { // a second pause is a no-op
		if err := s.PauseAccept(); err != nil {
			t.Fatalf("PauseAccept #%d: %v", i+1, err)
		}
	}
	if err := fresh(); err == nil {
		t.Fatal("a new connection was served while accepting is paused")
	}
	if err := get(open, openR); err != nil {
		t.Fatalf("a connection that was open before the pause was not served during it: %v", err)
	}

	if err := s.ResumeAccept(); err != nil {
		t.Fatalf("ResumeAccept: %v", err)
	}
	served("after the resume")
	if err := get(open, openR); err != nil {
		t.Fatalf("a connection that was open before the pause was not served after the resume: %v", err)
	}
}

// Pause and Resume from several goroutines on the default engine, under -race:
// no deadlock, and the last Resume serves again.
func TestPauseAcceptDefaultEngineConcurrent(t *testing.T) {
	s := New(Config{Addr: "127.0.0.1:0", Workers: 2, DisableDeferAccept: true})
	s.GET("/ping", func(c *Context) error { return c.String(http.StatusOK, "ok") })
	ctx, cancel := context.WithCancel(context.Background())
	startErr := make(chan error, 1)
	go func() { startErr <- s.StartWithContext(ctx) }()
	t.Cleanup(func() {
		cancel()
		sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer scancel()
		_ = s.Shutdown(sctx)
		<-startErr
	})
	var addr string
	for dl := time.Now().Add(15 * time.Second); addr == ""; time.Sleep(10 * time.Millisecond) {
		if a := s.Addr(); a != nil {
			addr = a.String()
		}
		if time.Now().After(dl) {
			t.Fatal("server did not bind")
		}
	}

	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for range 3 {
				if err := s.PauseAccept(); err != nil {
					t.Errorf("PauseAccept: %v", err)
					return
				}
				if err := s.ResumeAccept(); err != nil {
					t.Errorf("ResumeAccept: %v", err)
					return
				}
			}
		})
	}
	wg.Wait()
	if err := s.ResumeAccept(); err != nil {
		t.Fatal(err)
	}
	var err error
	for dl := time.Now().Add(10 * time.Second); time.Now().Before(dl); time.Sleep(25 * time.Millisecond) {
		var resp *http.Response
		resp, err = (&http.Client{Timeout: time.Second}).Get("http://" + addr + "/ping")
		if err == nil {
			_ = resp.Body.Close()
			return
		}
	}
	t.Fatalf("no connection was served after the concurrent pauses and resumes: %v", err)
}
