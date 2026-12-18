//go:build linux

package iouring

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// TestMetricsDuringListenIsRaceFree pins celeris#578. Listen starts the
// worker goroutines before it assigns e.workers, so Metrics (public,
// reachable from any handler through Server.EngineInfo) can read the
// slice while Listen writes it. probatorium's first -race matrix run
// reported that pair in 7 of 16 io_uring cells. This test hammers
// Metrics from the moment Listen is called until the address is
// published; under -race the old Metrics fails, the locked one does not.
//
// It waits for the address, not for the worker count: Metrics reads the
// count from the workers Listen has created (starting) as soon as they
// exist, long before Listen writes e.workers, so a count above 0 no longer
// says that the write has happened. Listen stores the address after the
// write, so the hammer runs through it.
func TestMetricsDuringListenIsRaceFree(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	cfg := resource.Config{
		Addr:      addr,
		Protocol:  engine.HTTP1,
		Resources: resource.Resources{Workers: 4},
	}
	e, err := New(cfg, &asyncChurnHandler{})
	if err != nil {
		skipHost(t, "iouring engine unavailable: %v", err)
	}

	// started closes after the reader's FIRST call, and the publish loop
	// below waits on it. Without that handshake the test raced itself: if
	// Listen published the worker count before the reader goroutine was
	// ever scheduled, stop was set first, the reader exited with n == 0 and
	// the test failed "the reader never ran" — a scheduling accident on a
	// loaded runner, not a defect in Metrics.
	var stop atomic.Bool
	reads := make(chan int64, 1)
	started := make(chan struct{})
	go func() {
		var n int64
		for !stop.Load() {
			_ = e.Metrics()
			n++
			if n == 1 {
				close(started)
			}
		}
		reads <- n
	}()
	<-started

	ctx, cancel := context.WithCancel(t.Context())
	errCh := make(chan error, 1)
	go func() { errCh <- e.Listen(ctx) }()
	defer func() {
		cancel()
		select {
		case <-errCh:
		case <-time.After(3 * time.Second):
		}
	}()

	// Wait for the address, which Listen stores after it has assigned
	// e.workers, whatever the count is: CI caps io_uring to a single worker
	// through RLIMIT_MEMLOCK, so the resolved count is not the requested one,
	// and the race is the same with one worker.
	deadline := time.Now().Add(5 * time.Second)
	for e.Addr() == nil {
		if time.Now().After(deadline) {
			t.Fatalf("address never published: %+v", e.Metrics())
		}
		time.Sleep(time.Millisecond)
	}
	stop.Store(true)
	if n := <-reads; n == 0 {
		t.Fatal("the reader never ran, despite the started handshake")
	}
}
