//go:build linux

package celeris_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris"

	"golang.org/x/sys/unix"
)

// listenReusePort1584 listens on addr with SO_REUSEPORT set, as the native
// engines' listening sockets are, so it joins their group on that port.
func listenReusePort1584(addr string) (net.Listener, error) {
	lc := net.ListenConfig{Control: func(_, _ string, rc syscall.RawConn) error {
		var serr error
		if err := rc.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, unix.SO_REUSEPORT, 1)
		}); err != nil {
			return err
		}
		return serr
	}}
	return lc.Listen(context.Background(), "tcp", addr)
}

// celeris#1584: the check startPickedWith1104 makes once the server's engine is
// listening sees a listening socket on the port that is not the server's. A
// socket joined to the epoll server's SO_REUSEPORT group, as a second server's
// engine would join it, is counted and refused; with it closed the port is the
// server's alone again.
func TestPortGuardSeesAnotherListener1584(t *testing.T) {
	s, addr := startPickedPing1104(t, celeris.Config{Engine: celeris.Epoll, Workers: 2}, ping1104)
	if err := checkOwnListeners1584(s, addr); err != nil {
		t.Fatalf("a server alone on its port: %v", err)
	}
	other, err := listenReusePort1584(addr)
	if err != nil {
		t.Fatalf("joining the server's SO_REUSEPORT group on %s: %v", addr, err)
	}
	err = checkOwnListeners1584(s, addr)
	_ = other.Close()
	if err == nil {
		t.Fatalf("a second listening socket on %s was not seen", addr)
	}
	t.Logf("refused as expected: %v", err)
	if err := checkOwnListeners1584(s, addr); err != nil {
		t.Fatalf("the second socket closed, the server alone again: %v", err)
	}
}

// celeris#1584: two native starters of this package forced onto one picked
// port at the same moment end on ports of their own, each answering as itself.
// Before pickMu1584, both could rebind the port with SO_REUSEPORT and share it
// (TestStartersForcedOntoOnePortEndOnPortsOfTheirOwn1104 measured it in 2 of 5
// runs on epoll and 2 of 3 on io_uring, and so runs only on std). With the lock
// the second pick finds the first engine's listening sockets on the port and is
// given a fresh one.
func TestNativeStartersForcedOntoOnePortEndOnPortsOfTheirOwn1584(t *testing.T) {
	for _, eng := range []celeris.EngineType{celeris.Epoll, celeris.IOUring, celeris.Adaptive} {
		t.Run(eng.String(), func(t *testing.T) {
			for round := range 5 {
				pick, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				port := pick.Addr().String()
				_ = pick.Close()
				func() {
					defer func(old func() (net.Listener, error)) { listenForStart1104 = old }(listenForStart1104)
					// The first picker is given the port; a picker that finds it
					// taken gets a fresh one, as another cell's pick would.
					listenForStart1104 = func() (net.Listener, error) {
						if ln, err := net.Listen("tcp", port); err == nil {
							return ln, nil
						}
						return net.Listen("tcp", "127.0.0.1:0")
					}
					var wg sync.WaitGroup
					addrs := make([]string, 2)
					answers := make([]string, 2)
					srvs := make([]*celeris.Server, 2)
					for i := range srvs {
						wg.Go(func() {
							token := fmt.Sprintf("server-%d-%d", round, i)
							s, addr, _ := startPicked1104(t, celeris.Config{Engine: eng, Workers: 2}, func(s *celeris.Server) {
								s.GET("/ping", func(c *celeris.Context) error { return c.String(http.StatusOK, "%s", token) })
							}, func(_ *celeris.Server, addr string, done <-chan error) error { return waitReady761(addr, done) })
							srvs[i], addrs[i] = s, addr
							// More than one request: on a shared port the kernel spreads
							// connections over both servers' listeners.
							for range 8 {
								resp, err := (&http.Client{Transport: &http.Transport{DisableKeepAlives: true}}).Get("http://" + addr + "/ping")
								if err != nil {
									answers[i] = err.Error()
									return
								}
								b, _ := io.ReadAll(resp.Body)
								_ = resp.Body.Close()
								if answers[i] = string(b); answers[i] != token {
									return
								}
							}
						})
					}
					wg.Wait()
					for i := range srvs {
						if want := fmt.Sprintf("server-%d-%d", round, i); answers[i] != want {
							t.Errorf("round %d: server %d at %s answered %q, want %q (its own /ping)", round, i, addrs[i], answers[i], want)
						}
					}
					if addrs[0] != "" && addrs[0] == addrs[1] {
						t.Errorf("round %d: both starters ended on %s", round, addrs[0])
					}
					for _, s := range srvs {
						if s != nil {
							ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
							_ = s.Shutdown(ctx)
							cancel()
						}
					}
				}()
				if t.Failed() {
					return
				}
			}
		})
	}
}
