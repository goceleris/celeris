//go:build linux

package epoll

import (
	"context"
	"errors"
	"net"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/portcheck"
	"github.com/goceleris/celeris/internal/resource"
)

func handedConfig1654(ln net.Listener) resource.Config {
	return resource.Config{Listener: ln, Protocol: engine.HTTP1, Resources: resource.Resources{Workers: 2}}
}

// TestHandOverGapMeasured1654 measures, on this host, the moment between the
// close of a listener handed to the engine and the first loop socket's listen
// (celeris#1654 (v)), in two arms run alternately: the order of this change
// (the bind probe, and /proc/net/tcp read only to word a refusal) and main's
// order, which read /proc/net/tcp in that moment first (the close hook makes
// that read where main made it). It logs the median and p99 of each arm; it
// judges nothing but that every start served.
func TestHandOverGapMeasured1654(t *testing.T) {
	const perArm = 150
	defer handOverClosedHook.Store(nil)
	defer listenedHook.Store(nil)
	gaps := map[string][]time.Duration{}
	for i := range 2 * perArm {
		arm := "this-change"
		if i%2 == 1 {
			arm = "main-order"
		}
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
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
		e, err := New(handedConfig1654(ln), okHandler658{})
		if err != nil {
			t.Fatalf("epoll engine: %v", err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- e.Listen(ctx) }()
		for dl := time.Now().Add(10 * time.Second); e.Addr() == nil; time.Sleep(time.Millisecond) {
			select {
			case err := <-done:
				cancel()
				t.Fatalf("round %d (%s): Listen returned before binding: %v", i, arm, err)
			default:
			}
			if time.Now().After(dl) {
				cancel()
				t.Fatalf("round %d (%s): the engine did not bind", i, arm)
			}
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("round %d (%s): Listen: %v", i, arm, err)
		}
		if t0.Load() == 0 || t1.Load() == 0 {
			t.Fatalf("round %d (%s): the hooks did not run", i, arm)
		}
		gaps[arm] = append(gaps[arm], time.Duration(t1.Load()-t0.Load()))
	}
	for _, arm := range []string{"main-order", "this-change"} {
		g := gaps[arm]
		slices.Sort(g)
		t.Logf("GAP1654 engine=epoll arm=%s n=%d median=%v p99=%v min=%v max=%v",
			arm, len(g), g[len(g)/2], g[(len(g)-1)*99/100], g[0], g[len(g)-1])
	}
}

// TestHandOverGapTakenIsWorded1654: a socket that takes the port in the moment
// between the close of the handed listener and the engine's bind gets the
// start refused with the text that says so (portcheck.ShareTakenInGap). A
// listener that already had SO_REUSEPORT proves nothing about its address,
// and its refusal keeps the probe's wording.
func TestHandOverGapTakenIsWorded1654(t *testing.T) {
	defer handOverClosedHook.Store(nil)
	for _, shared := range []bool{false, true} {
		var ln net.Listener
		var err error
		if shared {
			lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
				return c.Control(func(fd uintptr) { _ = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_REUSEPORT, 1) })
			}}
			ln, err = lc.Listen(context.Background(), "tcp4", "127.0.0.1:0")
		} else {
			ln, err = net.Listen("tcp4", "127.0.0.1:0")
		}
		if err != nil {
			t.Fatal(err)
		}
		var foreign net.Listener
		take := func(addr string) { foreign, _ = net.Listen("tcp4", addr) }
		handOverClosedHook.Store(&take)
		e, err := New(handedConfig1654(ln), okHandler658{})
		if err != nil {
			t.Fatalf("epoll engine: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err = e.Listen(ctx)
		cancel()
		handOverClosedHook.Store(nil)
		if foreign == nil {
			t.Fatalf("shared=%v: the test could not take the port in the moment", shared)
		}
		_ = foreign.Close()
		var inUse *portcheck.InUseError
		if !errors.Is(err, portcheck.ErrAddrInUse) || !errors.As(err, &inUse) {
			t.Fatalf("shared=%v: Listen = %v; want a refusal (ErrAddrInUse)", shared, err)
		}
		if shared {
			if inUse.Share == portcheck.ShareTakenInGap {
				t.Errorf("a listener that had SO_REUSEPORT got the taken-in-the-moment text: %v", err)
			}
			continue
		}
		if inUse.Share != portcheck.ShareTakenInGap || !strings.Contains(err.Error(), "had no listener for a moment") {
			t.Errorf("Listen = %v; want the taken-in-the-moment text (ShareTakenInGap)", err)
		}
		t.Logf("celeris1654 epoll refusal: %v", err)
	}
}

// TestHandOverRefusalWithoutProcIsNotTheGap1654: a handed listener whose
// socket is still open elsewhere (a copy File made) is refused by the probe.
// With /proc readable the refusal names the copy (ShareHandedOver). When /proc
// cannot be read (a sandbox, a hardened /proc: here a test seam), HandedOver
// sees no copy, and the refusal must not say the port was taken in the moment
// between the close and the bind, which is false there: it keeps the probe's
// wording, as on main.
func TestHandOverRefusalWithoutProcIsNotTheGap1654(t *testing.T) {
	for _, procReadable := range []bool{true, false} {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		f, err := ln.(*net.TCPListener).File() // the copy that keeps the socket listening
		if err != nil {
			t.Fatal(err)
		}
		if !procReadable {
			restore := portcheck.SetProcNetDirForTest(t.TempDir() + "/no-such-dir")
			defer restore()
		}
		e, err := New(handedConfig1654(ln), okHandler658{})
		if err != nil {
			t.Fatalf("epoll engine: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		err = e.Listen(ctx)
		cancel()
		_ = f.Close()
		var inUse *portcheck.InUseError
		if !errors.Is(err, portcheck.ErrAddrInUse) || !errors.As(err, &inUse) {
			t.Fatalf("procReadable=%v: Listen = %v; want a refusal (ErrAddrInUse)", procReadable, err)
		}
		if procReadable {
			if inUse.Share != portcheck.ShareHandedOver {
				t.Errorf("/proc readable: Listen = %v; want the copy named (ShareHandedOver)", err)
			}
			continue
		}
		want := (&portcheck.InUseError{Addr: inUse.Addr, Err: inUse.Err, Share: portcheck.ShareNo}).Error()
		if inUse.Share != portcheck.ShareNo || !strings.HasSuffix(err.Error(), want) ||
			strings.Contains(err.Error(), "had no listener for a moment") {
			t.Errorf("/proc unreadable: Listen = %v; want the probe's wording %q, not the taken-in-the-moment text", err, want)
		}
		t.Logf("celeris1654 epoll refusal without /proc: %v", err)
	}
}
