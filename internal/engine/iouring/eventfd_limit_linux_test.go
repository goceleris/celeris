//go:build linux

package iouring

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// With a limit, a worker that reached the limit resumes accepting only when a
// release wakes it through its eventfd, so a worker that cannot create the
// eventfd does not start: Listen returns an error that names MaxConns, the
// eventfd and the errno, and leaves no listener behind. With no limit nothing
// waits on the eventfd, and the same failure changes nothing.
func TestLimitRefusesToStartWithoutAWakeEventfd(t *testing.T) {
	orig := eventfdCreate
	eventfdCreate = func(uint, int) (int, error) { return -1, unix.EMFILE }
	t.Cleanup(func() { eventfdCreate = orig })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	listen := func(maxConns int, wait time.Duration) error {
		e, err := New(resource.Config{
			Addr:               addr,
			Protocol:           engine.Auto,
			Resources:          resource.Resources{Workers: 2, MaxConns: maxConns},
			DisableDeferAccept: true,
			Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
		}, newCarry543Handler())
		if err != nil {
			skipHost(t, "iouring engine unavailable: %v", err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), wait)
		defer cancel()
		return e.Listen(ctx)
	}

	err = listen(3, 10*time.Second)
	if err == nil {
		t.Fatal("a worker with a limit and no wake eventfd started")
	}
	if !strings.Contains(err.Error(), "wake eventfd") {
		if strings.Contains(err.Error(), "ring setup") {
			t.Skipf("io_uring cannot be set up here: %v", err)
		}
		t.Fatalf("the start failed for another reason: %v", err)
	}
	if !strings.Contains(err.Error(), "Config.MaxConns") {
		t.Errorf("the error does not name MaxConns: %v", err)
	}
	if !errors.Is(err, unix.EMFILE) {
		t.Errorf("the error does not carry the errno: %v", err)
	}
	// Nothing is left bound: the address can be taken again.
	l2, lerr := net.Listen("tcp", addr)
	if lerr != nil {
		t.Errorf("the failed start left a listener bound: %v", lerr)
	} else {
		_ = l2.Close()
	}

	// No limit: the workers run without the eventfd, as they always have.
	if err := listen(0, 300*time.Millisecond); err != nil && strings.Contains(err.Error(), "wake eventfd") {
		t.Errorf("a server with no limit was refused for the eventfd: %v", err)
	}
}
