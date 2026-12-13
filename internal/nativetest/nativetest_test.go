package nativetest_test

import (
	"context"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/nativetest"
	"github.com/goceleris/celeris/internal/portcheck"
)

// recorder is a testing.TB whose Fatal and Fatalf record the message and end
// the calling goroutine, as t.Fatal ends a test's, without failing the test
// that owns it. Logf is recorded as well as passed on.
type recorder struct {
	testing.TB
	mu     sync.Mutex
	logs   []string
	fatal  string
	failed bool
}

func (r *recorder) Fatal(args ...any) { r.die(fmt.Sprint(args...)) }

func (r *recorder) Fatalf(format string, args ...any) { r.die(fmt.Sprintf(format, args...)) }

func (r *recorder) Logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	r.mu.Lock()
	r.logs = append(r.logs, msg)
	r.mu.Unlock()
	r.Log(msg)
}

func (r *recorder) die(msg string) {
	r.mu.Lock()
	r.fatal, r.failed = msg, true
	r.mu.Unlock()
	runtime.Goexit()
}

func (r *recorder) retries() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, l := range r.logs {
		if strings.Contains(l, "starting a new server on a fresh port") {
			out = append(out, l)
		}
	}
	return out
}

// run calls fn with a recorder on its own goroutine and waits for it to
// return or to end at a Fatal.
func run(t *testing.T, fn func(tb testing.TB)) *recorder {
	t.Helper()
	rec := &recorder{TB: t}
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		fn(rec)
	}()
	select {
	case <-exited:
	case <-time.After(60 * time.Second):
		t.Fatal("harness: the helper neither returned nor failed within 60 s")
	}
	return rec
}

// fake is a Server. With fail set its Start closes the listener and returns
// fail at once; with early set it returns nil at once; otherwise it reports
// the listener's address after bindAfter and serves until Shutdown.
type fake struct {
	early     bool
	fail      error
	bindAfter time.Duration
	addr      atomic.Pointer[net.Addr]
	stop      chan struct{}
	stopOnce  sync.Once
}

func newFake(fail error, bindAfter time.Duration) *fake {
	return &fake{fail: fail, bindAfter: bindAfter, stop: make(chan struct{})}
}

func (f *fake) StartWithListener(ln net.Listener) error {
	if f.early {
		_ = ln.Close()
		return nil
	}
	if f.fail != nil {
		_ = ln.Close()
		return f.fail
	}
	select {
	case <-time.After(f.bindAfter):
	case <-f.stop:
		_ = ln.Close()
		return nil
	}
	a := ln.Addr()
	f.addr.Store(&a)
	<-f.stop
	_ = ln.Close()
	return nil
}

func (f *fake) Addr() net.Addr {
	if p := f.addr.Load(); p != nil {
		return *p
	}
	return nil
}

func (f *fake) Shutdown(context.Context) error {
	f.stopOnce.Do(func() { close(f.stop) })
	return nil
}

func inUse(addr string) error {
	return fmt.Errorf("epoll: %w", &portcheck.InUseError{Addr: addr, Err: syscall.EADDRINUSE})
}

// TestStartWaitsForTheServersOwnAddress: the helper hands the test no address
// before the server it started reports one, and the address it hands over is
// that server's.
func TestStartWaitsForTheServersOwnAddress(t *testing.T) {
	const late = 300 * time.Millisecond
	var f *fake
	begin := time.Now()
	r := nativetest.Start(t, func() *fake { f = newFake(nil, late); return f })
	if waited := time.Since(begin); waited < late {
		t.Fatalf("Start returned after %v, before the server reported its address (%v)", waited, late)
	}
	if r.Server != f || f.Addr() == nil || r.Addr != f.Addr().String() {
		t.Fatalf("Start returned %q of %p; the server %p reports %v", r.Addr, r.Server, f, f.Addr())
	}
	if err := r.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case <-r.Done():
	default:
		t.Fatal("Done is open after Stop")
	}
}

// TestStartRetriesAddrInUse: an address-in-use refusal starts a new server on
// a fresh listener, each retry logged, and the test goes on with the server
// that started.
func TestStartRetriesAddrInUse(t *testing.T) {
	const refusals = 3
	var made []*fake
	rec := run(t, func(tb testing.TB) {
		r := nativetest.Start(tb, func() *fake {
			var f *fake
			if len(made) < refusals {
				f = newFake(inUse("127.0.0.1:1"), 0)
			} else {
				f = newFake(nil, 0)
			}
			made = append(made, f)
			return f
		})
		if r.Server != made[len(made)-1] {
			tb.Fatalf("Start returned a server that is not the last one built")
		}
	})
	if rec.failed {
		t.Fatalf("the helper failed the test: %s", rec.fatal)
	}
	if len(made) != refusals+1 {
		t.Fatalf("%d servers built, want %d", len(made), refusals+1)
	}
	got := rec.retries()
	if len(got) != refusals {
		t.Fatalf("%d retries logged, want %d: %q", len(got), refusals, got)
	}
	for i, l := range got {
		if want := fmt.Sprintf("retry %d of %d", i+1, nativetest.AddrInUseRetries); !strings.Contains(l, want) {
			t.Errorf("log %d is %q, want it to say %q", i, l, want)
		}
	}
}

// TestStartFailsAfterAddrInUseRetries: a refusal that does not go away fails
// the test after AddrInUseRetries new servers.
func TestStartFailsAfterAddrInUseRetries(t *testing.T) {
	built := 0
	rec := run(t, func(tb testing.TB) {
		nativetest.Start(tb, func() *fake { built++; return newFake(inUse("127.0.0.1:1"), 0) })
		tb.Fatalf("harness: Start returned for a server that never started")
	})
	if !rec.failed || !strings.Contains(rec.fatal, "another listener holds the address") {
		t.Fatalf("failed=%v with %q; want the test failed with the refusal", rec.failed, rec.fatal)
	}
	if built != nativetest.AddrInUseRetries+1 {
		t.Fatalf("%d servers built, want %d", built, nativetest.AddrInUseRetries+1)
	}
	if n := len(rec.retries()); n != nativetest.AddrInUseRetries {
		t.Fatalf("%d retries logged, want %d", n, nativetest.AddrInUseRetries)
	}
}

// TestStartFailsAtOnceOnAnotherError: any other Start error fails the test at
// the first attempt, with that error, and nothing is retried.
func TestStartFailsAtOnceOnAnotherError(t *testing.T) {
	boom := errors.New("config validation: boom")
	built := 0
	begin := time.Now()
	rec := run(t, func(tb testing.TB) {
		nativetest.Start(tb, func() *fake { built++; return newFake(boom, 0) })
		tb.Fatalf("harness: Start returned for a server that never started")
	})
	if !rec.failed || !strings.Contains(rec.fatal, boom.Error()) {
		t.Fatalf("failed=%v with %q; want the test failed with %q", rec.failed, rec.fatal, boom)
	}
	if built != 1 || len(rec.retries()) != 0 {
		t.Fatalf("%d servers built and %d retries logged; want 1 and 0", built, len(rec.retries()))
	}
	if d := time.Since(begin); d > 5*time.Second {
		t.Fatalf("the failure took %v; want it at once", d)
	}
}

// TestStartFailsWhenStartReturnsNilEarly: a Start that returns nil before the
// server bound its address fails the test too.
func TestStartFailsWhenStartReturnsNilEarly(t *testing.T) {
	built := 0
	rec := run(t, func(tb testing.TB) {
		nativetest.Start(tb, func() *fake {
			built++
			f := newFake(nil, time.Hour)
			f.early = true
			return f
		})
		tb.Fatalf("harness: Start returned for a server that never bound")
	})
	if !rec.failed || !strings.Contains(rec.fatal, "returned nil before the server bound") || built != 1 {
		t.Fatalf("failed=%v with %q after %d servers; want one server and the early return reported", rec.failed, rec.fatal, built)
	}
}

// TestAbsentNeverTakesARefusal: Absent leaves out a server whose engine this
// host cannot run (StartOpts returns nil), but an address-in-use refusal is
// never taken for that: it is retried, as without Absent.
func TestAbsentNeverTakesARefusal(t *testing.T) {
	asked := 0
	absent := func(error) bool { asked++; return true }
	rec := run(t, func(tb testing.TB) {
		if r := nativetest.StartOpts(tb, func() *fake { return newFake(errors.New("io_uring not available on this system"), 0) },
			nativetest.Options[*fake]{Absent: absent}); r != nil {
			tb.Fatalf("StartOpts returned a server for an absent engine")
		}
	})
	if rec.failed || asked != 1 {
		t.Fatalf("absent engine: failed=%v (%q), Absent asked %d times; want a nil return after one question", rec.failed, rec.fatal, asked)
	}
	asked, built := 0, 0
	rec = run(t, func(tb testing.TB) {
		r := nativetest.StartOpts(tb, func() *fake {
			built++
			if built == 1 {
				return newFake(inUse("127.0.0.1:1"), 0)
			}
			return newFake(nil, 0)
		}, nativetest.Options[*fake]{Absent: absent})
		if r == nil {
			tb.Fatalf("a refused start was taken for an absent engine")
		}
	})
	if rec.failed || asked != 0 || len(rec.retries()) != 1 {
		t.Fatalf("refusal: failed=%v (%q), Absent asked %d times, %d retries; want a retry and no question", rec.failed, rec.fatal, asked, len(rec.retries()))
	}
}

// TestSkipNeverTakesARefusalOrADidNotBind: a Skip that says yes to every
// error is still not asked about an address refusal (retried) or the
// helper's own finding that the server did not bind (a Start that returned
// nil first here; a hang is the same error type): that fails the test, as
// the sites' own "never bound" checks did.
func TestSkipNeverTakesARefusalOrADidNotBind(t *testing.T) {
	asked := 0
	skip := func(error) bool { asked++; return true }
	built := 0
	rec := run(t, func(tb testing.TB) {
		r := nativetest.StartOpts(tb, func() *fake {
			built++
			if built == 1 {
				return newFake(inUse("127.0.0.1:1"), 0)
			}
			return newFake(nil, 0)
		}, nativetest.Options[*fake]{Skip: skip})
		if r == nil {
			tb.Fatalf("no server")
		}
	})
	if rec.failed || asked != 0 || len(rec.retries()) != 1 {
		t.Fatalf("refusal: failed=%v (%q), Skip asked %d times, %d retries; want one retry and no question", rec.failed, rec.fatal, asked, len(rec.retries()))
	}
	rec = run(t, func(tb testing.TB) {
		nativetest.StartOpts(tb, func() *fake {
			f := newFake(nil, time.Hour)
			f.early = true
			return f
		}, nativetest.Options[*fake]{Skip: skip, Absent: skip})
		tb.Fatalf("harness: Start returned for a server that never bound")
	})
	if !rec.failed || asked != 0 || !strings.Contains(rec.fatal, "before the server bound") {
		t.Fatalf("did not bind: failed=%v (%q), Skip/Absent asked %d times; want the test failed and no question", rec.failed, rec.fatal, asked)
	}
}

// TestNoMemlockRetryFailsAtOnce: with NoMemlockRetry an ENOMEM start fails
// at the first attempt; without it, it is retried with a new server.
func TestNoMemlockRetryFailsAtOnce(t *testing.T) {
	enomem := errors.New("worker 0 ring setup: io_uring_setup: cannot allocate memory")
	built := 0
	rec := run(t, func(tb testing.TB) {
		nativetest.StartOpts(tb, func() *fake { built++; return newFake(enomem, 0) },
			nativetest.Options[*fake]{NoMemlockRetry: true})
		tb.Fatalf("harness: Start returned for a server that never started")
	})
	if !rec.failed || built != 1 {
		t.Fatalf("NoMemlockRetry: failed=%v after %d servers; want a failure at the first", rec.failed, built)
	}
	built = 0
	rec = run(t, func(tb testing.TB) {
		nativetest.StartOpts(tb, func() *fake {
			built++
			if built < 3 {
				return newFake(enomem, 0)
			}
			return newFake(nil, 0)
		}, nativetest.Options[*fake]{})
	})
	if rec.failed || built != 3 {
		t.Fatalf("ENOMEM retry: failed=%v (%q) after %d servers; want a start at the third", rec.failed, rec.fatal, built)
	}
}
