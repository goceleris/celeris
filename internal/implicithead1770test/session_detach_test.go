package implicithead1770test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/session"
)

// celeris#1770: the session middleware behind a detached stream. Its cookie is
// in the copy of the headers Detach takes; its before-send function, which runs
// at the first use on the stream's goroutine, takes the cookie back from that
// copy when the save fails; a session first changed after Detach sends none
// (the Context reads as written from Detach on).

// saveStore1770 is a session store whose Set fails when fail is true.
type saveStore1770 struct {
	fail  bool
	saves atomic.Int32
}

var errSave1770 = errors.New("save refused")

func (s *saveStore1770) Get(context.Context, string) ([]byte, error) {
	return nil, errors.New("no such session")
}

func (s *saveStore1770) Set(context.Context, string, []byte, time.Duration) error {
	s.saves.Add(1)
	if s.fail {
		return errSave1770
	}
	return nil
}

func (s *saveStore1770) Delete(context.Context, string) error { return nil }

// sessionHandler1770 detaches and writes the head from a goroutine it waits
// for. Kinds: "before" changes the session before Detach; "after" after it;
// "two" takes two writers before the first use, so that the second writes once
// the first was refused.
func sessionHandler1770(c *celeris.Context) error {
	kind := c.Param("kind")
	if kind != "after" {
		session.FromContext(c).Set("k", "v")
	}
	done := c.Detach()
	sw := c.StreamWriter()
	second := sw
	if kind == "two" {
		second = c.StreamWriter()
	}
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		defer done()
		if kind == "after" {
			session.FromContext(c).Set("k", "v")
		}
		if kind == "two" {
			_ = sw.WriteHeader(200, [][2]string{{"x-writer", "first"}})
		}
		_ = second.WriteHeader(200, [][2]string{{"x-writer", "second"}})
		_, _ = second.Write([]byte("hello"))
		_ = second.Close()
	}()
	<-finished
	return nil
}

// lateHandler1770 changes the session, detaches and returns at once: the save
// after the chain runs first, and the head is written after it.
func lateHandler1770(c *celeris.Context) error {
	session.FromContext(c).Set("k", "v")
	done := c.Detach()
	sw := c.StreamWriter()
	go func() {
		defer done()
		time.Sleep(100 * time.Millisecond)
		_ = sw.WriteHeader(200, nil)
		_, _ = sw.Write([]byte("hello"))
		_ = sw.Close()
	}()
	return nil
}

// head1770of returns the response's header fields; the body may be cut.
func head1770of(t *testing.T, proto, url string) http.Header {
	t.Helper()
	client, closeIdle := client1770(proto)
	defer closeIdle()
	resp, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s over %s: %v", url, proto, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.Header
}

func sessionCookie1770(h http.Header) bool {
	for _, v := range h.Values("Set-Cookie") {
		if strings.HasPrefix(v, "celeris_session=") {
			return true
		}
	}
	return false
}

func TestDetachedSessionCookie1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			for _, failing := range []bool{false, true} {
				t.Run(map[bool]string{false: "saved", true: "save-fails"}[failing], func(t *testing.T) {
					store := &saveStore1770{fail: failing}
					srv := startServer1770(t, cell, func(s *celeris.Server, _ *rec1770) {
						// A middleware that sets a header after Next: with -race it
						// sees a before-send function that writes the live list.
						s.Use(func(c *celeris.Context) error {
							err := c.Next()
							c.SetHeader("x-after-next", "1")
							return err
						})
						s.Use(session.New(session.Config{Store: store}))
						s.GET("/s/:kind", sessionHandler1770).Async()
						s.GET("/late", lateHandler1770).Async()
					})
					kinds := []string{"before", "after", "two"}
					if !failing {
						kinds = []string{"before", "after"}
					}
					for _, proto := range []string{"h1", "h2"} {
						for _, kind := range kinds {
							if failing && kind != "two" {
								// The only writer is refused and nothing is sent.
								continue
							}
							t.Run(proto+"/"+kind, func(t *testing.T) {
								before := store.saves.Load()
								h := head1770of(t, proto, "http://"+srv.addr+"/s/"+kind)
								if store.saves.Load() == before {
									t.Fatal("the session was not saved")
								}
								if h.Get("x-writer") != "second" {
									t.Fatalf("x-writer = %q: %v", h.Get("x-writer"), h)
								}
								want := !failing && kind == "before"
								if got := sessionCookie1770(h); got != want {
									t.Errorf("session cookie on the head = %v, want %v: %v", got, want, h)
								}
							})
						}
						if cell.engine != celeris.Std && proto == "h1" {
							// Native HTTP/1 only: the other writers refuse a write
							// after the handler's return.
							t.Run(proto+"/save-before-the-head", func(t *testing.T) {
								h := head1770of(t, proto, "http://"+srv.addr+"/late")
								if got := sessionCookie1770(h); got != !failing {
									t.Errorf("session cookie on the head = %v, want %v: %v", got, !failing, h)
								}
							})
						}
					}
				})
			}
		})
	}
}
