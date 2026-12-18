package celeristest_test

// celeris#1615: under ToHandler a StreamWriter call made once the request is
// over (the handler returned without Detach, or done was called) returns
// ErrStreamEnded and sends nothing, as on the std engine, and one in progress
// when the request ends is cut rather than left inside net/http's finished
// response. Here, in a package of the module's tests that runs as a user's
// race build does, also: a ToHandler handler that detaches keeps its Context
// until done.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// tohandler1615Serve mounts h with ToHandler and closes returned when
// ServeHTTP has returned (one request per test).
func tohandler1615Serve(t *testing.T, returned chan struct{}, h celeris.HandlerFunc) string {
	t.Helper()
	th := celeris.ToHandler(h)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(returned)
		th.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// tohandler1615Late makes every call a kept StreamWriter can make and returns
// those that were not refused with ErrStreamEnded.
func tohandler1615Late(sw *celeris.StreamWriter) []string {
	var bad []string
	if _, err := sw.Write([]byte("late")); !errors.Is(err, stream.ErrStreamEnded) {
		bad = append(bad, fmt.Sprintf("Write: %v", err))
	}
	if err := sw.Flush(); !errors.Is(err, stream.ErrStreamEnded) {
		bad = append(bad, fmt.Sprintf("Flush: %v", err))
	}
	if err := sw.WriteHeader(200, nil); !errors.Is(err, stream.ErrStreamEnded) {
		bad = append(bad, fmt.Sprintf("WriteHeader: %v", err))
	}
	if err := sw.Close(); !errors.Is(err, stream.ErrStreamEnded) {
		bad = append(bad, fmt.Sprintf("Close: %v", err))
	}
	return bad
}

// A StreamWriter the handler hands to a goroutine and returns without Detach:
// the goroutine's calls after ServeHTTP returned are refused.
func TestToHandlerKeptWriterIsRefused1615(t *testing.T) {
	late := make(chan []string, 1)
	returned := make(chan struct{})
	url := tohandler1615Serve(t, returned, func(c *celeris.Context) error {
		sw := c.StreamWriter()
		if sw == nil {
			return errors.New("StreamWriter is nil under ToHandler")
		}
		_ = sw.WriteHeader(200, [][2]string{{"content-type", "text/plain"}})
		_, _ = sw.Write([]byte("in-handler"))
		go func() {
			<-returned
			late <- tohandler1615Late(sw)
		}()
		return nil
	})
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "in-handler" {
		t.Fatalf("body %q, want \"in-handler\"", body)
	}
	if bad := <-late; len(bad) > 0 {
		t.Fatalf("calls of a kept StreamWriter after ServeHTTP returned, not refused with ErrStreamEnded: %v", bad)
	}
}

// A detached goroutine that calls done and then writes again is refused.
func TestToHandlerWriteAfterDoneIsRefused1615(t *testing.T) {
	late := make(chan []string, 1)
	returned := make(chan struct{})
	url := tohandler1615Serve(t, returned, func(c *celeris.Context) error {
		done := c.Detach()
		sw := c.StreamWriter()
		go func() {
			_ = sw.WriteHeader(200, nil)
			_, _ = sw.Write([]byte("before-done"))
			done()
			<-returned
			late <- tohandler1615Late(sw)
		}()
		return nil
	})
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "before-done" {
		t.Fatalf("body %q, want \"before-done\"", body)
	}
	if bad := <-late; len(bad) > 0 {
		t.Fatalf("calls after done and ServeHTTP's return, not refused with ErrStreamEnded: %v", bad)
	}
}

// A goroutine is parked inside a Write (the client reads nothing, so the
// connection's buffers are full) when the handler returns without Detach.
// ServeHTTP does not wait for the client: the write is cut, ServeHTTP returns
// within 5 s, and the goroutine's next call is refused.
func TestToHandlerWriteInProgressAtTheReturnIsCut1615(t *testing.T) {
	var written atomic.Int64
	loopErr := make(chan error, 1)
	late := make(chan []string, 1)
	handlerReturning := make(chan time.Time, 1)
	returned := make(chan struct{})
	url := tohandler1615Serve(t, returned, func(c *celeris.Context) error {
		sw := c.StreamWriter()
		_ = sw.WriteHeader(200, nil)
		go func() {
			chunk := make([]byte, 64<<10)
			for {
				if _, err := sw.Write(chunk); err != nil {
					loopErr <- err
					<-returned
					late <- tohandler1615Late(sw)
					return
				}
				written.Add(int64(len(chunk)))
			}
		}()
		// Return once the goroutine is parked: no progress for 300 ms.
		last, still := int64(-1), time.Now()
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
			if n := written.Load(); n != last {
				last, still = n, time.Now()
			} else if n > 0 && time.Since(still) > 300*time.Millisecond {
				break
			}
		}
		handlerReturning <- time.Now()
		return nil
	})
	addr := strings.TrimPrefix(url, "http://")
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if _, err := fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	var at time.Time
	select {
	case at = <-handlerReturning:
	case <-time.After(30 * time.Second):
		t.Fatal("the handler did not return")
	}
	select {
	case <-returned:
		if d := time.Since(at); d > 5*time.Second {
			t.Errorf("ServeHTTP returned %v after the handler", d)
		}
	case <-time.After(5 * time.Second):
		// Unblock the parked write so the test can end, then fail.
		_, _ = io.Copy(io.Discard, bufio.NewReader(conn))
		t.Fatal("ServeHTTP did not return within 5 s of the handler, with a write parked in net/http")
	}
	if err := <-loopErr; err == nil {
		t.Fatal("the parked write returned no error")
	}
	if bad := <-late; len(bad) > 0 {
		t.Fatalf("calls after the cut, not refused with ErrStreamEnded: %v", bad)
	}
}

// A ToHandler handler that detaches keeps its Context until done: its
// goroutine reads the request 50 ms after the handler returned and writes it.
// In a race or validation build, with no test-only seam here, a Context
// released at the handler's return would panic on that read.
func TestToHandlerDetachedGoroutineReadsItsRequest1615(t *testing.T) {
	url := tohandler1615Serve(t, make(chan struct{}), func(c *celeris.Context) error {
		done := c.Detach()
		sw := c.StreamWriter()
		go func() {
			defer done()
			time.Sleep(50 * time.Millisecond)
			var v string
			func() {
				defer func() {
					if p := recover(); p != nil {
						v = fmt.Sprintf("panic: %v", p)
					}
				}()
				v = strings.Clone(c.Header("x-id"))
			}()
			_ = sw.WriteHeader(200, nil)
			_, _ = sw.Write([]byte(v))
		}()
		return nil
	})
	req, _ := http.NewRequest(http.MethodGet, url, nil)
	req.Header.Set("x-id", "one")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(body) != "one" {
		t.Fatalf("the detached goroutine wrote %q, want \"one\"", body)
	}
}
