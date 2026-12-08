package redis

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"
)

// A failed dial answers err.(net.Error) as its cause does. A handshake that the
// server refused with a reply (-WRONGPASS) is a *RedisError, which is not a
// net.Error: a caller that retries on a net.Error must not retry a wrong
// password. (The reader's demonstration for #1646.)
func TestHandshakeReplyIsNotANetError1619(t *testing.T) {
	srv := startFakeRedis(t, func(cmd []string, w *bufio.Writer) {
		writeError(w, "WRONGPASS invalid username-password pair or user is disabled.")
	})
	c, err := NewClient(srv.Addr(), WithPassword("bad"), WithDialTimeout(2*time.Second))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, gerr := c.Get(ctx, "k")
	if gerr == nil {
		t.Fatal("GET after a refused handshake succeeded")
	}
	if _, isNet := gerr.(net.Error); isNet {
		t.Errorf("GET after a -WRONGPASS handshake returned %T %v, which is a net.Error; the server's reply is not", gerr, gerr)
	}
	var rerr *RedisError
	if !errors.As(gerr, &rerr) || rerr.Prefix != "WRONGPASS" {
		t.Errorf("GET after a -WRONGPASS handshake returned %v, which errors.As does not match to the server's *RedisError", gerr)
	}
}

// For every kind of dial error, err.(net.Error) on the marked error answers as
// on the cause itself (main returned the cause).
func TestDialErrorIsANetErrorExactlyWhenItsCauseIs1619(t *testing.T) {
	for _, cause := range []error{
		&net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")},
		&net.OpError{Op: "dial", Net: "tcp", Err: os.ErrDeadlineExceeded},
		context.DeadlineExceeded,
		context.Canceled,
		&RedisError{Prefix: "WRONGPASS", Msg: "invalid username-password pair"},
		&RedisError{Prefix: "NOAUTH", Msg: "Authentication required."},
		&RedisError{Prefix: "LOADING", Msg: "Redis is loading the dataset in memory"},
		fmt.Errorf("celeris-redis: handshake timed out after 5s: %w", context.DeadlineExceeded),
		errors.New("celeris-redis: event loop has 0 workers"),
	} {
		cne, causeIsNet := cause.(net.Error)
		ne, isNet := dialFailed(cause).(net.Error)
		if isNet != causeIsNet {
			t.Errorf("%T %v: the marked error is a net.Error %v, the cause %v", cause, cause, isNet, causeIsNet)
			continue
		}
		if isNet && ne.Timeout() != cne.Timeout() {
			t.Errorf("%T %v: Timeout %v, the cause's %v", cause, cause, ne.Timeout(), cne.Timeout())
		}
	}
}
