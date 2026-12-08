package redis

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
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
		var d *dialError
		if errors.As(err, &d) {
			return
		}
	}
	t.Fatalf("PINGs to the dead node %s never had to dial: last %v", addr, err)
}
