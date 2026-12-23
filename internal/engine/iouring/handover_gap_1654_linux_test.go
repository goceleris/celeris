//go:build linux

package iouring

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/portcheck"
	"github.com/goceleris/celeris/internal/resource"
)

func handedConfig1654(ln net.Listener) resource.Config {
	// Two workers: a Workers value that is set must be at least 2 (Config
	// validation), and two is what the package's other starts use.
	return resource.Config{Listener: ln, Protocol: engine.HTTP1, Resources: resource.Resources{Workers: 2}}
}

// TestHandOverGapMeasured1654 is the io_uring arm of the epoll test of the same
// name: the moment between the close of a handed listener and the first
// worker socket's listen, in this change's order and in main's (a
// /proc/net/tcp read first), run alternately; median and p99 logged. Fewer
// rounds than epoll, and a start that meets the runner's RLIMIT_MEMLOCK is
// retried as the rest of the package's starts are (retryRingENOMEM). The
// hand-over does not depend on the tier: it runs at every tier.
func TestHandOverGapMeasured1654(t *testing.T) {
	const perArm = 60
	defer handOverClosedHook.Store(nil)
	defer listenedHook.Store(nil)
	gaps := map[string][]time.Duration{}
	for i := range 2 * perArm {
		arm := "this-change"
		if i%2 == 1 {
			arm = "main-order"
		}
		var gap time.Duration
		_, tries, err := retryRingENOMEM(func() error {
			ln, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				return err
			}
			inode := portcheck.ListenerInode(ln)
			var t0, t1 atomic.Int64
			closed := func(addr string) {
				t0.Store(time.Now().UnixNano())
				if arm == "main-order" {
					_ = portcheck.HandedOver(addr, parseAddr, inode)
				}
			}
			listened := func() { t1.CompareAndSwap(0, time.Now().UnixNano()) }
			handOverClosedHook.Store(&closed)
			listenedHook.Store(&listened)
			e, err := New(handedConfig1654(ln), testHandler{})
			if err != nil {
				_ = ln.Close()
				return err
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- e.Listen(ctx) }()
			for dl := time.Now().Add(10 * time.Second); e.Addr() == nil; time.Sleep(time.Millisecond) {
				select {
				case err := <-done:
					cancel()
					if err == nil {
						err = errors.New("Listen returned nil before binding")
					}
					return err
				default:
				}
				if time.Now().After(dl) {
					cancel()
					if lerr := <-done; lerr != nil {
						return lerr
					}
					return errors.New("the engine did not bind")
				}
			}
			cancel()
			if err := <-done; err != nil {
				return err
			}
			if t0.Load() == 0 || t1.Load() == 0 {
				return errors.New("the hooks did not run")
			}
			gap = time.Duration(t1.Load() - t0.Load())
			return nil
		})
		if err != nil {
			skipOrFail656(t, "round %d (%s), %d tries: io_uring engine did not start here: %v", i, arm, tries, err)
		}
		gaps[arm] = append(gaps[arm], gap)
	}
	for _, arm := range []string{"main-order", "this-change"} {
		g := gaps[arm]
		slices.Sort(g)
		t.Logf("GAP1654 engine=io_uring arm=%s n=%d median=%v p99=%v min=%v max=%v",
			arm, len(g), g[len(g)/2], g[(len(g)-1)*99/100], g[0], g[len(g)-1])
	}
}

// TestHandOverGapTakenIsWorded1654: a socket that takes the port in the moment
// between the close of the handed listener and the engine's bind gets the
// start refused with the text that says so (portcheck.ShareTakenInGap). The
// refusal comes before any ring is made.
func TestHandOverGapTakenIsWorded1654(t *testing.T) {
	defer handOverClosedHook.Store(nil)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var foreign net.Listener
	take := func(addr string) { foreign, _ = net.Listen("tcp4", addr) }
	handOverClosedHook.Store(&take)
	e, err := New(handedConfig1654(ln), testHandler{})
	if err != nil {
		skipOrFail656(t, "%s", fmt.Sprintf("iouring engine unavailable: %v", err))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err = e.Listen(ctx)
	cancel()
	if foreign == nil {
		t.Fatal("the test could not take the port in the moment")
	}
	_ = foreign.Close()
	var inUse *portcheck.InUseError
	if !errors.Is(err, portcheck.ErrAddrInUse) || !errors.As(err, &inUse) ||
		inUse.Share != portcheck.ShareTakenInGap || !strings.Contains(err.Error(), "had no listener for a moment") {
		t.Fatalf("Listen = %v; want the taken-in-the-moment refusal (ShareTakenInGap)", err)
	}
	t.Logf("celeris1654 io_uring refusal: %v", err)
}
