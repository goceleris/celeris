//go:build linux

package celeris

import (
	"bufio"
	"context"
	"io"
	"net"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// closeAnswer reads one response head and body from br: the status line, the
// number of "connection: close" lines and of connection lines, and the body.
func closeAnswer(br *bufio.Reader) (line string, closes, conns int, body string, err error) {
	line, err = br.ReadString('\n')
	if err != nil {
		return
	}
	n := 0
	for {
		var l string
		if l, err = br.ReadString('\n'); err != nil {
			return
		}
		if l == "\r\n" {
			break
		}
		k, v, _ := strings.Cut(strings.ToLower(strings.TrimRight(l, "\r\n")), ":")
		v = strings.TrimSpace(v)
		switch k {
		case "connection":
			conns++
			if v == "close" {
				closes++
			}
		case "content-length":
			for _, d := range v {
				n = n*10 + int(d-'0')
			}
		}
	}
	b := make([]byte, n)
	_, err = io.ReadFull(br, b)
	body = string(b)
	return
}

// TestStatusOutsideThreeDigitsCloses pins a response with a status below 100,
// which goes out as 500, as a final response: a "connection: close" it carries
// closes the connection, and one written after Shutdown began says so.
func TestStatusOutsideThreeDigitsCloses(t *testing.T) {
	for _, engine := range []struct {
		name string
		e    EngineType
	}{{"epoll", Epoll}, {"io_uring", IOUring}, {"adaptive", Adaptive}} {
		for _, status := range []int{0, -1, 200} {
			for _, mode := range []string{"handler-close", "shutdown"} {
				t.Run(engine.name+"/"+mode+"/"+strconv.Itoa(status), func(t *testing.T) {
					s := New(Config{Engine: engine.e})
					in := make(chan struct{}, 1)
					gate := make(chan struct{})
					s.GET("/x", func(c *Context) error {
						if mode == "handler-close" {
							c.SetHeader("connection", "close")
						} else {
							in <- struct{}{}
							<-gate
						}
						return c.String(status, "body")
					}).Async()
					s.GET("/next", func(c *Context) error { return c.String(200, "next") })
					ln, err := net.Listen("tcp", "127.0.0.1:0")
					if err != nil {
						t.Fatal(err)
					}
					addr := ln.Addr().String()
					ctx, cancel := context.WithCancel(context.Background())
					done := make(chan error, 1)
					go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
					defer func() { cancel(); <-done }()
					for deadline := time.Now().Add(10 * time.Second); s.Addr() == nil && time.Now().Before(deadline); {
						runtime.Gosched()
						time.Sleep(time.Millisecond)
					}
					time.Sleep(50 * time.Millisecond)
					conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
					if err != nil {
						t.Fatal(err)
					}
					defer func() { _ = conn.Close() }()
					_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
					if _, err := io.WriteString(conn, "GET /x HTTP/1.1\r\nHost: h\r\n\r\n"); err != nil {
						t.Fatal(err)
					}
					shut := make(chan error, 1)
					if mode == "shutdown" {
						select {
						case <-in:
						case <-time.After(10 * time.Second):
							t.Fatal("the handler never ran")
						}
						go func() {
							sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
							defer scancel()
							shut <- s.Shutdown(sctx)
						}()
						// The listeners close after the flag the writer reads.
						for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); {
							c, err := net.DialTimeout("tcp", addr, 100*time.Millisecond)
							if err != nil {
								break
							}
							_ = c.Close()
							time.Sleep(5 * time.Millisecond)
						}
						time.Sleep(50 * time.Millisecond)
						close(gate)
					}
					br := bufio.NewReader(conn)
					line, closes, conns, body, err := closeAnswer(br)
					want := "HTTP/1.1 500 "
					if status == 200 {
						want = "HTTP/1.1 200 "
					}
					if err != nil || !strings.HasPrefix(line, want) || body != "body" {
						t.Fatalf("response: %q body %q err=%v, want %sbody", line, body, err, want)
					}
					if closes != 1 || conns != 1 {
						t.Errorf("%d connection lines, %d of them close; want one, close", conns, closes)
					}
					_, _ = io.WriteString(conn, "GET /next HTTP/1.1\r\nHost: h\r\n\r\n")
					if rest, err := br.ReadString('\n'); err == nil {
						t.Errorf("the connection went on serving: %q", rest)
					} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
						t.Error("the connection stayed open")
					}
					if mode == "shutdown" {
						if err := <-shut; err != nil {
							t.Errorf("Shutdown: %v", err)
						}
					}
				})
			}
		}
	}
}
