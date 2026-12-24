//go:build linux

package singleflight

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

type sfAnswer struct {
	status int
	body   string
	hit    string
	err    error
}

// TestWaiterAnswersAnUnwrittenLeader pins what a waiter gets when the leader's
// handler returns without writing: an error that the error handler answers, or
// nil, which the server answers with an empty 200. The waiter must answer as
// the leader does, with a response a client can frame, and its connection must
// serve the next request.
func TestWaiterAnswersAnUnwrittenLeader(t *testing.T) {
	modes := []struct {
		name    string
		onError bool
		fail    func(c *celeris.Context) error
		status  int
	}{
		{"httperror", false, func(*celeris.Context) error { return celeris.NewHTTPError(404, "gone") }, 404},
		{"error", false, func(*celeris.Context) error { return errors.New("broke") }, 500},
		{"custom-handler", true, func(*celeris.Context) error { return errors.New("broke") }, 418},
		{"nil-nothing", false, func(*celeris.Context) error { return nil }, 200},
	}
	for _, m := range modes {
		for _, a := range sfArms(t) {
			for _, proto := range []string{"h1", "h2c"} {
				t.Run(m.name+"/"+a.name+"/"+proto, func(t *testing.T) {
					joined := make(chan struct{}, 1)
					prev := testHookWaiterJoined
					testHookWaiterJoined = func() { joined <- struct{}{} }
					t.Cleanup(func() { testHookWaiterJoined = prev })
					leaderIn := make(chan struct{}, 1)
					gate, release := sfGate()

					addr, stop := sfStartServer(t, func() *celeris.Server {
						srv := celeris.New(celeris.Config{Engine: a.engine, AsyncHandlers: a.async})
						if m.onError {
							srv.OnError(func(c *celeris.Context, err error) {
								_ = c.String(418, "custom: %s", err.Error())
							})
						}
						srv.GET("/x", func(c *celeris.Context) error {
							leaderIn <- struct{}{}
							<-gate
							return m.fail(c)
						}).Use(New()).Async()
						srv.GET("/next", func(c *celeris.Context) error { return c.String(200, "next") })
						return srv
					})
					defer stop()
					defer release()

					leader := sfClient(t, addr, proto)
					waiter := sfClient(t, addr, proto)
					lead := make(chan sfAnswer, 1)
					wait := make(chan sfAnswer, 1)
					go func() { lead <- leader("/x") }()
					sfReceive(t, leaderIn, "the leader never ran")
					go func() { wait <- waiter("/x") }()
					sfReceive(t, joined, "the waiter never joined")
					release()

					l := sfReceive(t, lead, "no answer for the leader")
					w := sfReceive(t, wait, "no answer for the waiter")
					if l.err != nil || w.err != nil {
						t.Fatalf("leader err=%v waiter err=%v", l.err, w.err)
					}
					if l.status != m.status {
						t.Fatalf("leader: status %d, want %d", l.status, m.status)
					}
					if w.status != l.status || w.body != l.body {
						t.Fatalf("waiter: %d %q, leader: %d %q", w.status, w.body, l.status, l.body)
					}
					// An empty 200 the handler never wrote leaves without the
					// Context's headers on std and HTTP/2 (celeris#1788).
					if w.hit != "HIT" && m.status != 200 {
						t.Fatalf("waiter: x-singleflight=%q, want HIT", w.hit)
					}
					if n := waiter("/next"); n.err != nil || n.status != 200 || n.body != "next" {
						t.Fatalf("next request on the waiter's connection: %d %q err=%v", n.status, n.body, n.err)
					}
				})
			}
		}
	}
}

func sfReceive[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatal(what)
		panic("unreachable")
	}
}

// sfClient returns a function that sends a GET on one connection of its own and
// reads the whole response. For HTTP/1.1 it reads the bytes itself, so a
// response that leaves bytes behind fails the next read.
func sfClient(t *testing.T, addr, proto string) func(path string) sfAnswer {
	t.Helper()
	read := func(resp *http.Response, err error) sfAnswer {
		if err != nil {
			return sfAnswer{err: err}
		}
		defer func() { _ = resp.Body.Close() }()
		b, err := io.ReadAll(resp.Body)
		if err == nil && resp.ContentLength >= 0 && resp.ContentLength != int64(len(b)) {
			err = errors.New("Content-Length " + strconv.FormatInt(resp.ContentLength, 10) + " for " + strconv.Itoa(len(b)) + " bytes")
		}
		return sfAnswer{status: resp.StatusCode, body: string(b), hit: resp.Header.Get("x-singleflight"), err: err}
	}
	if proto == "h2c" {
		protocols := new(http.Protocols)
		protocols.SetUnencryptedHTTP2(true)
		tr := &http.Transport{Protocols: protocols}
		t.Cleanup(tr.CloseIdleConnections)
		cl := &http.Client{Transport: tr, Timeout: 10 * time.Second}
		return func(path string) sfAnswer { return read(cl.Get("http://" + addr + path)) }
	}
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	br := bufio.NewReader(conn)
	return func(path string) sfAnswer {
		_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.WriteString(conn, "GET "+path+" HTTP/1.1\r\nHost: sf\r\n\r\n"); err != nil {
			return sfAnswer{err: err}
		}
		return read(http.ReadResponse(br, nil))
	}
}
