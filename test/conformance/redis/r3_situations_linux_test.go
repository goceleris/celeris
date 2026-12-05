//go:build redis && linux

package redis_test

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	celredis "github.com/goceleris/celeris/driver/redis"
	"github.com/goceleris/celeris/test/internal/supporttable"
)

// TestRESPLargeWriteBySituation runs a 5 MiB SET in every situation of the R3
// case table, on a server the test starts itself. On Linux a single write of
// 4 MiB or more fails with "worker write queue full" unless the client runs on
// the event loops of a started server's engine, or on a server that has an
// Async or UsesDriver route or sets AsyncHandlers:
//
//	no WithEngine                                      fails (TestRESPLargeAndBinaryBulk)
//	WithEngine, a route marked Async or UsesDriver,
//	  or AsyncHandlers true                            works, opened before or after Start
//	WithEngine, none of those, opened AFTER Start      works on epoll and adaptive, fails on std
//	WithEngine, none of those, opened BEFORE Start     fails
//
// The failing situations are classified R3 (a classified cell must fail with
// the engine's queue error, and the run fails when one starts to work); the
// working ones are ordinary cells. io_uring behaves as epoll in the case table
// the situations come from (measured on main, a 5 MiB Set over std, epoll,
// io_uring and adaptive); it is not run here, because a server that cannot
// start an io_uring engine (a host with the syscall disabled) would fail the
// suite, so its rows are recorded in the gap, not tested. The cases do not
// depend on CELERIS_CONFORMANCE_ENGINE, so they run only when it is unset.
func TestRESPLargeWriteBySituation(t *testing.T) {
	if engineProvider() != nil {
		return
	}
	known := rtKnownBugRunner(t, connectClient(t))
	const size = 5 << 20
	payload := bytes.Repeat([]byte("0123456789abcdef\r\n"), size/18+1)[:size]

	engines := []struct {
		name   string
		engine celeris.EngineType
		native bool
	}{{"std", celeris.Std, false}, {"epoll", celeris.Epoll, true}, {"adaptive", celeris.Adaptive, true}}
	routes := []string{"no-route", "async-route", "usesdriver-route", "async-handlers"}

	for _, e := range engines {
		for _, route := range routes {
			for _, after := range []bool{false, true} {
				// Fails: nothing marks the server as driver-aware, and the client
				// opened before Start, or after Start on the std engine.
				fails := route == "no-route" && (!after || !e.native)
				order := "before-start"
				if after {
					order = "after-start"
				}
				t.Run(fmt.Sprintf("%s/%s/%s", e.name, route, order), func(t *testing.T) {
					srv := celeris.New(celeris.Config{Addr: "127.0.0.1:0", Engine: e.engine, AsyncHandlers: route == "async-handlers"})
					r := srv.GET("/ping", func(c *celeris.Context) error { return c.String(200, "ok") })
					switch route {
					case "async-route":
						r.Async()
					case "usesdriver-route":
						r.UsesDriver()
					}
					open := func() *celredis.Client {
						c, err := celredis.NewClient(addrFromEnv(t), append(clientOpts(), celredis.WithEngine(srv))...)
						if err != nil {
							t.Fatalf("NewClient: %v", err)
						}
						t.Cleanup(func() { _ = c.Close() })
						if err := c.Ping(ctxWithTimeout(t, 5*time.Second)); err != nil {
							t.Fatalf("Ping: %v", err)
						}
						return c
					}
					start := func() {
						ln, err := net.Listen("tcp", "127.0.0.1:0")
						if err != nil {
							t.Fatalf("Listen: %v", err)
						}
						startErr := make(chan error, 1)
						go func() { startErr <- srv.StartWithListener(ln) }()
						t.Cleanup(func() {
							ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							defer cancel()
							_ = srv.Shutdown(ctx)
						})
						for i := 0; i < 400; i++ {
							select {
							case err := <-startErr:
								t.Fatalf("the server did not start: %v", err)
							default:
							}
							// A native engine publishes its event-loop provider a moment
							// after it answers: a client opened before that runs standalone.
							if e.native && srv.EventLoopProvider() == nil {
								time.Sleep(50 * time.Millisecond)
								continue
							}
							if resp, err := http.Get("http://" + ln.Addr().String() + "/ping"); err == nil {
								_ = resp.Body.Close()
								if resp.StatusCode == 200 {
									return
								}
							}
							time.Sleep(50 * time.Millisecond)
						}
						t.Fatalf("the server did not answer in 20 s")
					}
					var c *celredis.Client
					if after {
						start()
						c = open()
					} else {
						c = open()
						start()
					}
					k := uniqueKey(t, "r3")
					cleanupKeys(t, c, k)
					ctx := ctxWithTimeout(t, 60*time.Second)
					roundTrip := func(t supporttable.T) {
						if err := c.SetBytes(ctx, k, payload, 0); err != nil {
							supporttable.Err(t, err, "SetBytes of %d bytes: %v", size, err)
						}
						got, err := c.GetBytes(ctx, k)
						if err != nil {
							supporttable.Err(t, err, "GetBytes: %v", err)
						}
						if !bytes.Equal(got, payload) {
							t.Fatalf("GetBytes: %d bytes back, want %d", len(got), size)
						}
					}
					if fails {
						known.Run(t, rtBugR3, rtKnownBugs, roundTrip)
						return
					}
					roundTrip(t)
				})
			}
		}
	}
}
