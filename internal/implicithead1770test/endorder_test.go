package implicithead1770test

import (
	"io"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// celeris#1770: a detached request's response ends when done has been called
// and the handler has returned, and its writers are stopped at that moment.

// deferredHandler1770 is a synchronous handler that detaches and leaves the end
// of its response to deferred calls that run after done.
func deferredHandler1770(c *celeris.Context) error {
	done := c.Detach()
	sw := c.StreamWriter()
	if c.Param("kind") == "plain" {
		// The head, then only a deferred trailer and Close.
		if err := sw.WriteHeader(200, nil); err != nil {
			return err
		}
		defer func() { _ = sw.Close() }()
		defer func() { _, _ = sw.Write([]byte("trailer")) }()
		defer done()
		return nil
	}
	switch c.Param("kind") {
	case "head":
		if err := sw.WriteHeader(200, nil); err != nil {
			return err
		}
	case "body":
		if _, err := sw.Write([]byte("body ")); err != nil {
			return err
		}
	} // "nothing": the first use of the writer comes after done
	nothing := c.Param("kind") == "nothing"
	defer func() { _ = sw.Close() }()
	defer func() { _ = sw.Flush() }()
	defer func() { _, _ = sw.Write([]byte("trailer")) }()
	defer func() {
		// The head itself after done; after a head already sent, nothing.
		if nothing {
			_ = sw.WriteHeader(201, nil)
		} else {
			_ = sw.WriteHeader(202, nil)
		}
	}()
	defer done()
	return nil
}

// TestDeferredOrdersAreWhole1770: what calls deferred before done send
// (WriteHeader, Write, Flush, Close) is sent, on every engine, over HTTP/1.1 and HTTP/2, inline and Async,
// 20 requests each.
func TestDeferredOrdersAreWhole1770(t *testing.T) {
	want := map[string]string{"plain": "trailer", "head": "trailer", "body": "body trailer", "nothing": "trailer"}
	status := map[string]int{"plain": 200, "head": 200, "body": 200, "nothing": 201}
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, func(s *celeris.Server, _ *rec1770) {
				s.GET("/inline/:kind", deferredHandler1770)
				s.GET("/pool/:kind", deferredHandler1770).Async()
			})
			for _, proto := range []string{"h1", "h2"} {
				for _, route := range []string{"inline", "pool"} {
					for _, kind := range []string{"plain", "head", "body", "nothing"} {
						t.Run(proto+"/"+route+"/"+kind, func(t *testing.T) {
							client, closeIdle := client1770(proto)
							defer closeIdle()
							bad, first := 0, ""
							for range 20 {
								resp, err := client.Get("http://" + srv.addr + "/" + route + "/" + kind)
								if err != nil {
									t.Fatalf("GET: %v", err)
								}
								body, err := io.ReadAll(resp.Body)
								_ = resp.Body.Close()
								if err != nil || resp.StatusCode != status[kind] || string(body) != want[kind] {
									bad++
									first = resp.Status + " " + string(body)
									if err != nil {
										first += " " + err.Error()
									}
								}
							}
							if bad != 0 {
								t.Errorf("%d of 20 not whole, the last: %q, want body %q", bad, first, want[kind])
							}
						})
					}
				}
			}
		})
	}
}

// spin1770 burns about d without giving up the processor.
func spin1770(d time.Duration) {
	for start := time.Now(); time.Since(start) < d; {
	}
}

// raced1770 is what one request's goroutine wrote after done.
type raced1770 struct {
	accepted int
	refused  int
}

// TestDoneBesideTheReturn1770: a goroutine calls done and goes on writing while
// its handler returns, the two started together and each delayed by a varying
// few microseconds, so that the return lands before done, between two Writes,
// inside one, and after the last. Every Write is on the wire before the end of
// the response or is answered with an error. 1000 requests in each cell; the
// unit jobs run it under the race detector.
//
// std is the exception, as it was (celeris#1571): net/http ends the response at
// the handler's return, and a call that is inside it then is cut, the response
// with it. There a cut response is counted and logged; one that arrives whole
// still holds every accepted Write.
func TestDoneBesideTheReturn1770(t *testing.T) {
	const requests, writes = 1000, 8
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			out := make(chan raced1770, 1)
			var seq atomic.Uint32
			srv := startServer1770(t, cell, func(s *celeris.Server, _ *rec1770) {
				h := func(c *celeris.Context) error {
					done := c.Detach()
					sw := c.StreamWriter()
					if _, err := sw.Write([]byte("[")); err != nil {
						return err
					}
					n := seq.Add(1)
					var ready, start atomic.Bool
					go func() {
						var got raced1770
						ready.Store(true)
						for !start.Load() {
						}
						spin1770(time.Duration(n%7) * 2 * time.Microsecond)
						done()
						for range writes {
							spin1770(2 * time.Microsecond)
							if _, err := sw.Write([]byte("x")); err != nil {
								got.refused++
							} else {
								got.accepted++
							}
						}
						out <- got
					}()
					for !ready.Load() {
						runtime.Gosched()
					}
					start.Store(true)
					spin1770(time.Duration(n%31) * 2 * time.Microsecond)
					return nil
				}
				s.GET("/r", h).Async()
			})
			protos := []string{"h1"}
			if cell.engine != celeris.Std {
				protos = append(protos, "h2")
			}
			for _, proto := range protos {
				t.Run(proto, func(t *testing.T) {
					client, closeIdle := client1770(proto)
					defer closeIdle()
					var lost, total raced1770
					bad, mixed, cut, first := 0, 0, 0, ""
					for range requests {
						var body []byte
						resp, err := client.Get("http://" + srv.addr + "/r")
						if err == nil {
							body, err = io.ReadAll(resp.Body)
							_ = resp.Body.Close()
						}
						var got raced1770
						select {
						case got = <-out:
						case <-time.After(5 * time.Second):
							t.Fatalf("the goroutine did not finish (the request: %v)", err)
						}
						total.accepted += got.accepted
						total.refused += got.refused
						if got.accepted != 0 && got.refused != 0 {
							mixed++
						}
						if err != nil && cell.engine == celeris.Std {
							cut++
							continue
						}
						sent := strings.Count(string(body), "x")
						if err != nil || sent < got.accepted {
							lost.accepted += got.accepted - sent
							bad++
							first = string(body)
							if err != nil {
								first += " " + err.Error()
							}
						}
					}
					t.Logf("RACE1770 %s %s: %d writes accepted, %d refused, %d of %d requests with both, %d cut", cell.name, proto, total.accepted, total.refused, mixed, requests, cut)
					// Both outcomes, or the cell did not put the two beside each
					// other (which takes more than one processor).
					if runtime.GOMAXPROCS(0) > 1 && (total.accepted == 0 || total.refused == 0) {
						t.Errorf("the return never landed among the writes: %d accepted, %d refused", total.accepted, total.refused)
					}
					if bad != 0 {
						t.Errorf("%d of %d responses lack %d accepted writes or are cut; one: %q", bad, requests, lost.accepted, first)
					}
				})
			}
		})
	}
}
