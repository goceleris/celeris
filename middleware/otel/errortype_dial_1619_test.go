package otel

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	"github.com/goceleris/celeris/driver/redis"
)

// redisGetError returns the error of a GET on a new Client for addr.
func redisGetError(t *testing.T, addr string, opts ...redis.Option) error {
	t.Helper()
	opts = append(opts, redis.WithDialTimeout(2*time.Second))
	c, err := redis.NewClient(addr, opts...)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = c.Get(ctx, "k")
	if err == nil {
		t.Fatalf("GET on %s succeeded", addr)
	}
	return err
}

// recordedExceptionType is the exception.type attribute recordError records
// for err.
func recordedExceptionType(t *testing.T, err error) string {
	t.Helper()
	exp := tracetest.NewInMemoryExporter()
	tracer := sdktrace.NewTracerProvider(sdktrace.WithSyncer(exp)).Tracer("t")
	_, span := tracer.Start(context.Background(), "s")
	recordError(span, err)
	span.End()
	spans := exp.GetSpans()
	if len(spans) != 1 || len(spans[0].Events) != 1 {
		t.Fatalf("%T: %d spans, want one with one event", err, len(spans))
	}
	for _, kv := range spans[0].Events[0].Attributes {
		if kv.Key == "exception.type" {
			return kv.Value.AsString()
		}
	}
	t.Fatalf("%T: no exception.type attribute", err)
	return ""
}

// wrongPassRedis is a fake server that answers every command with
// -WRONGPASS.
func wrongPassRedis(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer func() { _ = conn.Close() }()
				r := bufio.NewReader(conn)
				for {
					if err := skipRESPCommand(r); err != nil {
						return
					}
					if _, err := io.WriteString(conn, "-WRONGPASS invalid username-password pair or user is disabled.\r\n"); err != nil {
						return
					}
				}
			}(conn)
		}
	}()
	return ln.Addr().String()
}

// skipRESPCommand reads one command (an array of bulk strings) from r.
func skipRESPCommand(r *bufio.Reader) error {
	line, err := r.ReadString('\n')
	if err != nil {
		return err
	}
	if !strings.HasPrefix(line, "*") {
		return nil // an inline command is one line
	}
	n, err := strconv.Atoi(strings.TrimSpace(line[1:]))
	if err != nil {
		return err
	}
	for range n {
		hdr, err := r.ReadString('\n')
		if err != nil {
			return err
		}
		size, err := strconv.Atoi(strings.TrimSpace(hdr[1:]))
		if err != nil {
			return err
		}
		if _, err := r.Discard(size + 2); err != nil {
			return err
		}
	}
	return nil
}

type marker1619 struct{ cause error }

func (e *marker1619) Error() string      { return "marked" }
func (e *marker1619) MarkerCause() error { return e.cause }

// errorType looks through a marker once and only at the top: an error that
// wraps a marker, and a marker without a cause, are named by their own type.
func TestErrorTypeMarkerOnlyAtTop1619(t *testing.T) {
	inner := &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("refused")}
	for _, c := range []struct {
		err  error
		want string
	}{
		{&marker1619{cause: inner}, "*net.OpError"},
		{&marker1619{}, "*otel.marker1619"},
		{fmt.Errorf("get: %w", &marker1619{cause: inner}), "*fmt.wrapError"},
		{&marker1619{cause: &marker1619{cause: inner}}, "*otel.marker1619"},
	} {
		if got := errorType(c.err); got != c.want {
			t.Errorf("errorType(%#v) = %q, want %q", c.err, got, c.want)
		}
	}
}

// A failed redis dial records the exception.type main recorded for it before
// the driver marked dial errors (celeris#1619): the dial's own error type, not
// the driver's unexported marker.
func TestErrorTypeRedisDialFailure1619(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		gerr := redisGetError(t, addr)
		if got, want := recordedExceptionType(t, gerr), "*net.OpError"; got != want {
			t.Errorf("refused dial (%T %v): exception.type %q, want %q", gerr, gerr, got, want)
		}
	})
	t.Run("wrongpass", func(t *testing.T) {
		gerr := redisGetError(t, wrongPassRedis(t), redis.WithPassword("bad"))
		if got, want := recordedExceptionType(t, gerr), "*redis.RedisError"; got != want {
			t.Errorf("-WRONGPASS handshake (%T %v): exception.type %q, want %q", gerr, gerr, got, want)
		}
	})
}
