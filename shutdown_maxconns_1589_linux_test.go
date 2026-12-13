//go:build linux

package celeris

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/limit"
)

// TestShutdownDrainHonoursMaxConns1589: the shutdown's drain of the accept
// queues (celeris#1589) takes a Config.MaxConns slot for every connection it
// accepts, as every other accept does. With MaxConns 2 reached by two
// kept-alive connections and six more waiting in the kernel's queue, a
// graceful Shutdown serves at most the slots that free up (never past
// MaxConns), and the limiter's count is 0 once the server has stopped: every
// slot given back at a close was taken first. (Found by the review of #1606:
// io_uring's drain accepted without a slot, served all six and left the count
// at -6.) On epoll, io_uring and adaptive.
func TestShutdownDrainHonoursMaxConns1589(t *testing.T) {
	const maxConns, queued = 2, 6
	for _, e := range nativeEngines1589 {
		t.Run(e.String(), func(t *testing.T) {
			requireEngine1589(t, e)
			addr := "127.0.0.1:" + strconv.Itoa(port1589(t))
			s := New(Config{Engine: e, Workers: 2, MaxConns: maxConns, Addr: addr, ShutdownTimeout: 10 * time.Second})
			s.GET("/x", func(c *Context) error { return c.String(http.StatusOK, "x") })
			done := make(chan error, 1)
			go func() { done <- s.Start() }()
			for dl := time.Now().Add(20 * time.Second); s.Addr() == nil; time.Sleep(2 * time.Millisecond) {
				select {
				case err := <-done:
					t.Fatalf("%v did not start: %v", e, err)
				default:
				}
				if time.Now().After(dl) {
					t.Fatalf("%v did not start", e)
				}
			}
			ep := s.engineRef.Load()
			if ep == nil {
				t.Fatal("no engine")
			}
			lp, ok := (*ep).(interface{ ConnLimiter() *limit.Limiter })
			if !ok || lp.ConnLimiter() == nil {
				t.Fatalf("%v has no connection limiter with MaxConns set", e)
			}
			lim := lp.ConnLimiter()
			type cl struct {
				c  net.Conn
				br *bufio.Reader
			}
			dial := func() cl {
				c, err := net.DialTimeout("tcp", addr, 5*time.Second)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = c.Close() })
				if _, err := io.WriteString(c, "GET /x HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
				return cl{c, bufio.NewReader(c)}
			}
			answered := func(x cl, d time.Duration) bool {
				_ = x.c.SetReadDeadline(time.Now().Add(d))
				resp, err := http.ReadResponse(x.br, nil)
				if err != nil {
					return false
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				return true
			}
			for i := range maxConns {
				if !answered(dial(), 5*time.Second) {
					t.Fatalf("kept-alive connection %d was not served", i)
				}
			}
			var wait []cl
			for range queued {
				wait = append(wait, dial())
			}
			for _, x := range wait {
				if answered(x, 200*time.Millisecond) {
					t.Fatal("PREMISE: a connection past MaxConns was served before the shutdown")
				}
			}
			before := lim.Count()
			sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer scancel()
			if err := s.Shutdown(sctx); err != nil {
				t.Errorf("Shutdown: %v", err)
			}
			select {
			case <-done:
			case <-time.After(15 * time.Second):
				t.Fatal("the server did not stop")
			}
			servedPast := 0
			for _, x := range wait {
				if answered(x, 2*time.Second) {
					servedPast++
				}
			}
			after := lim.Count()
			t.Logf("celeris1589 drain under MaxConns: engine=%v max=%d queued_past_the_limit=%d served_of_them=%d limiter_count before shutdown %d, after %d", e, maxConns, queued, servedPast, before, after)
			if before != maxConns {
				t.Errorf("PREMISE: the limiter counted %d before the shutdown, want %d", before, maxConns)
			}
			if servedPast > maxConns {
				t.Errorf("%d of the %d connections queued past MaxConns=%d were served by the shutdown: more than the slots that can free up", servedPast, queued, maxConns)
			}
			if after != 0 {
				t.Errorf("the limiter's count is %d after the server stopped, want 0 (a slot given back that was never taken)", after)
			}
		})
	}
}
