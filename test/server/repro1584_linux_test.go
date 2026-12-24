//go:build linux && repro1584

package celeris_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// The reproduction of celeris#1584, behind the build tag repro1584 so that it
// does not run in the normal suite:
//
//	go test -race -tags repro1584 -run '^TestRepro1584SharedPort$' -v ./test/server
//
// In CI job 146534727402 the io_uring/ka-frag and adaptive/ka-frag cells of
// TestShutdownPartialHeadHeld_1225 were started on the same picked port, 1.5 ms
// apart. Both engines closed the picked listener and rebound the port with
// SO_REUSEPORT, so the two servers were one SO_REUSEPORT group and each accepted
// part of the other's connections. Each attempt here builds that end state on
// purpose and runs the ka-frag set-up and check of the cell on it:
//
//   - an adaptive rig B and an io_uring rig A, both through startRig1208;
//   - shared-port arm: A's picked listener is bound with SO_REUSEPORT to B's
//     port, and portGuard1584 is off, so A starts there as it could before
//     celeris#1584 (pickMu1584 does not order a forced pick, and the check of
//     the port's listeners is what is turned off);
//   - own-port arm: A is started by the helper as it is now, on a port of its
//     own;
//   - on A: idleConns1225 keep-alive conns each served once, a holder served
//     once, then "GET /ping HTT" on the holder and waitServerReadAll1166, then
//     Shutdown of A with budget1225, as heldAttempt1225 does.
//
// It counts the attempts in which Shutdown of A returned before the budget
// (the CI message, "Shutdown returned <nil> after 1ms"), in which the holder was
// accepted by B (B's conn count rose when the holder was dialed), and in which
// A's conn count stayed short of base+idleConns1225+1 for 2 s (the adaptive
// cell's CI message, "the engine counts 14 conns, want 33"). An arm fails when
// any Shutdown of A returned before the budget, the verdict of the cell: the
// shared-port arm is expected to fail, the own-port arm to pass. The attempts
// per arm are REPRO1584_N (default 20); the io_uring tier is the usual
// CELERIS_MAX_IOURING_TIER.
func TestRepro1584SharedPort(t *testing.T) {
	n := 20
	if v, err := strconv.Atoi(os.Getenv("REPRO1584_N")); err == nil && v > 0 {
		n = v
	}
	for _, shared := range []bool{true, false} {
		arm := "own-port"
		if shared {
			arm = "shared-port"
		}
		t.Run(arm, func(t *testing.T) {
			var early, onB, both, short, seen int
			for i := range n {
				r := repro1584Attempt(t, shared)
				t.Logf("attempt %d: shutdown %v after %v (early=%v); holder on B=%v; A counts %d, want %d (short=%v); A's port check: %v",
					i, r.shut.err, r.shut.at.Round(time.Millisecond), r.early, r.holderOnB, r.aCount, r.aWant, r.short, r.guard)
				if r.early {
					early++
				}
				if r.holderOnB {
					onB++
				}
				if r.early && r.holderOnB {
					both++
				}
				if r.short {
					short++
				}
				if r.guard != nil {
					seen++
				}
				if t.Failed() {
					break // a set-up failure: the attempt said nothing
				}
			}
			fmt.Printf("REPRO1584 %s: N=%d; Shutdown of A returned before the %v budget: %d; holder accepted by B: %d; both: %d; A's conn count short of base+%d: %d; the port check saw another listener: %d\n",
				arm, n, budget1225, early, onB, both, idleConns1225+1, short, seen)
			if early > 0 {
				t.Errorf("%s: Shutdown of A returned before the %v budget in %d of %d attempts (the holder was on B in %d of them)", arm, budget1225, early, n, both)
			}
		})
	}
}

type repro1584Result struct {
	shut          shut1225
	early         bool
	holderOnB     bool
	aCount, aWant int64
	short         bool
	guard         error // what checkOwnListeners1584 says of A's port once A is up
}

func repro1584Attempt(t *testing.T, shared bool) repro1584Result {
	t.Helper()
	var res repro1584Result
	b := startRig1208(t, celeris.Config{Engine: celeris.Adaptive, DisableDeferAccept: true}, routes1208)
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = b.s.Shutdown(ctx)
		cancel()
		select {
		case <-b.done:
		case <-time.After(10 * time.Second):
			t.Error("B did not stop")
		}
	}()
	if shared {
		old, oldGuard := listenForStart1104, portGuard1584
		listenForStart1104 = func() (net.Listener, error) { return listenReusePort1584(b.addr) }
		portGuard1584 = false
		defer func() { listenForStart1104, portGuard1584 = old, oldGuard }()
	}
	// The shared arm needs ReusePort: since celeris#1606 a start on a port another socket
	// already holds is refused unless the config asks for SO_REUSEPORT.
	a := startRig1208(t, celeris.Config{Engine: celeris.IOUring, DisableDeferAccept: true, ReusePort: shared}, routes1208)
	if shared {
		if a.addr != b.addr {
			t.Fatalf("shared arm: A is on %s, B on %s", a.addr, b.addr)
		}
	}
	res.guard = checkOwnListeners1584(a.s, a.addr)
	base := settledEngineMetrics1104Server(a.s)
	var conns []net.Conn
	for range idleConns1225 {
		c := a.dial()
		if o := send1208(c, get1208, 0); !o.answered() || o.close {
			t.Fatalf("an idle keep-alive conn before the shutdown: %v", o)
		}
		conns = append(conns, c)
	}
	bBefore := b.s.EngineInfo().Metrics.AcceptCount
	holder := a.dial()
	if o := send1208(holder, get1208, 0); !o.answered() || o.close {
		t.Fatalf("the holder's first request: %v", o)
	}
	res.holderOnB = b.s.EngineInfo().Metrics.AcceptCount > bBefore
	res.aWant = base + idleConns1225 + 1
	for dl := time.Now().Add(2 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		res.aCount = a.s.EngineInfo().Metrics.ActiveConnections
		if res.aCount >= res.aWant {
			break
		}
		if time.Now().After(dl) {
			res.short = true
			break
		}
	}
	if _, err := io.WriteString(holder, kaFrag1225.payload); err != nil {
		t.Fatal(err)
	}
	waitServerReadAll1166(t, a.addr, append([]net.Conn{holder}, conns...)...)
	begin := time.Now()
	res.shut = waitShut1225(t, a.shutdownBy1225(begin, budget1225), budget1225)
	res.early = res.shut.at < budget1225
	_ = holder.Close()
	for _, c := range conns {
		_ = c.Close()
	}
	select {
	case <-a.done:
	case <-time.After(10 * time.Second):
		t.Error("A did not stop")
	}
	return res
}
