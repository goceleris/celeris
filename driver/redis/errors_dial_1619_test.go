package redis

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"testing"
	"time"

	"github.com/goceleris/celeris/driver/internal/async"
)

// A failed dial is marked as one (dialError) and still matches its cause; the
// error of a command whose connection closed after the write is not.
func TestSentNothingIsTheRefusalOrTheDial1619(t *testing.T) {
	cause := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	d := dialFailed(cause)
	if !sentNothing(d) {
		t.Error("a failed dial does not count as nothing sent")
	}
	var op *net.OpError
	if !errors.As(d, &op) || op != cause {
		t.Error("a failed dial no longer matches its *net.OpError")
	}
	if d.Error() != cause.Error() {
		t.Errorf("a failed dial reads %q, want its cause's text %q", d.Error(), cause.Error())
	}
	if !errors.Is(dialFailed(context.DeadlineExceeded), context.DeadlineExceeded) {
		t.Error("a dial cut by its context no longer matches context.DeadlineExceeded")
	}
	for _, err := range []error{ErrClosed, io.EOF, cause, errors.New("simulated connection failure")} {
		if sentNothing(err) {
			t.Errorf("%v counts as nothing sent", err)
		}
	}
	if !sentNothing(innerAcquireErr(fmt.Errorf("x: %w", async.ErrPoolClosed))) {
		t.Error("a refusal before the write does not count as nothing sent")
	}
}

// onlyDialsLeft1619 waits until the ClusterClient holds no idle connection to
// the node at addr, which the test has just killed or severed. A connection
// the node closed, whose close the client has not seen yet, would carry the
// next command to the node; that command fails after it was written, and since
// celeris#1619 its error is returned instead of the command running again on
// the new primary. The tests that call this assert what happens to commands
// that lost the primary before they were sent. It takes the node's idle
// connections with PINGs until a PING has to dial, and the dial fails.
func onlyDialsLeft1619(t *testing.T, cc *ClusterClient, addr string) {
	t.Helper()
	cc.mu.RLock()
	n := cc.nodes[addr]
	cc.mu.RUnlock()
	if n == nil {
		t.Fatalf("no node %s", addr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var err error
	for range 1000 {
		err = n.client.Ping(ctx)
		if isDialFailure(err) {
			return
		}
	}
	t.Fatalf("PINGs to the dead node %s never had to dial: last %v", addr, err)
}

// A failed dial whose cause is a net.Error is still one, as the cause was on main:
// a caller's err.(net.Error) and its Timeout keep working.
func TestDialErrorIsANetError1619(t *testing.T) {
	cause := &net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded}
	timeout := dialFailed(cause)
	ne, ok := timeout.(net.Error)
	if !ok || !ne.Timeout() {
		t.Errorf("a dial that timed out: net.Error %v, Timeout %v; want true, true", ok, ok && ne.Timeout())
	}
	// Temporary is forwarded too (through its own interface: net.Error.Temporary
	// is deprecated).
	tmp, ok := timeout.(interface{ Temporary() bool })
	if want := error(cause).(interface{ Temporary() bool }).Temporary(); !ok || tmp.Temporary() != want {
		t.Errorf("a dial that timed out: Temporary method %v, want present and %v (the cause's)", ok, want)
	}
	if !isDialFailure(timeout) || !isDialFailure(dialFailed(errors.New("plain"))) {
		t.Error("a failed dial, net.Error or not, is not recognised as one")
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	c, err := NewClient(addr, WithDialTimeout(2*time.Second))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, gerr := c.Get(ctx, "k")
	if gerr == nil {
		t.Fatal("GET on a closed port succeeded")
	}
	if _, ok := gerr.(net.Error); !ok {
		t.Errorf("GET on a closed port returned %T %v, which is not a net.Error", gerr, gerr)
	}
	var op *net.OpError
	if !errors.As(gerr, &op) || op.Op != "dial" {
		t.Errorf("GET on a closed port returned %v, which errors.As does not match to a dial *net.OpError", gerr)
	}
}
