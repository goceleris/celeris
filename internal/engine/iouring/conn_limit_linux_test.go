//go:build linux

package iouring

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/limit"
	"github.com/goceleris/celeris/internal/resource"
)

// The accept of a worker with a connection limit (conn_limit.go): the way it is
// armed follows the headroom, the exact way counts exactly, and the residue of
// the other way is counted and closed.

func TestAcceptViaPollFollowsTheHeadroom(t *testing.T) {
	old := connLimitBurst
	connLimitBurst = 100
	t.Cleanup(func() { connLimitBurst = old })

	w := &Worker{
		limiter:  limit.New(1000),
		resolved: resource.ResolvedResources{Workers: 2},
		tier:     &highTier{multishotAccept: true},
	}
	// The margin is 2 workers * 100: 200. Headroom 1000 is above it.
	if w.acceptViaPoll() {
		t.Fatal("poll mode with a headroom of 1000 over a margin of 200")
	}
	for range 799 {
		w.limiter.TryAcquire()
	}
	if w.limiter.Headroom() != 201 || w.acceptViaPoll() {
		t.Fatalf("headroom %d: poll mode above the margin", w.limiter.Headroom())
	}
	w.limiter.TryAcquire()
	if !w.acceptViaPoll() {
		t.Fatalf("headroom %d: multishot at the margin", w.limiter.Headroom())
	}
	// Fixed files and a tier without multishot accept never use the accept SQE.
	w2 := &Worker{limiter: limit.New(1 << 20), resolved: resource.ResolvedResources{Workers: 2}, tier: &highTier{multishotAccept: true}, fixedFiles: true}
	if !w2.acceptViaPoll() {
		t.Fatal("fixed files: multishot accept")
	}
	w3 := &Worker{limiter: limit.New(1 << 20), resolved: resource.ResolvedResources{Workers: 2}, tier: &baseTier{}}
	if !w3.acceptViaPoll() {
		t.Fatal("a tier without multishot accept: multishot accept")
	}
}

// startLimited starts an engine with MaxConns max on two workers.
func startLimited(t *testing.T, n int) (*Engine, string) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("pick port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	e, err := New(resource.Config{
		Addr:               addr,
		Protocol:           engine.Auto,
		Resources:          resource.Resources{Workers: 2, MaxConns: n},
		DisableDeferAccept: true,
		Logger:             slog.New(slog.NewTextHandler(io.Discard, nil)),
	}, newCarry543Handler())
	if err != nil {
		skipHost(t, "iouring engine unavailable: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { _ = e.Listen(ctx); close(done) }()
	t.Cleanup(func() { cancel(); <-done })
	for dl := time.Now().Add(15 * time.Second); (e.Addr() == nil || e.NumWorkers() == 0) && time.Now().Before(dl); {
		time.Sleep(2 * time.Millisecond)
	}
	if e.Addr() == nil {
		t.Fatal("engine did not bind")
	}
	return e, addr
}

type limClient struct {
	net.Conn
	br             *bufio.Reader
	answeredBefore bool
}

func limDial(t *testing.T, addr string) *limClient {
	t.Helper()
	c, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return &limClient{Conn: c, br: bufio.NewReader(c)}
}

// answered: true once a response arrives, false on a quiet d, and an error when
// the connection is closed on the client.
func (c *limClient) answered(d time.Duration) (bool, error) {
	_, _ = io.WriteString(c, "")
	_ = c.SetReadDeadline(time.Now().Add(d))
	if _, err := c.br.Peek(1); err != nil {
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return false, nil
		}
		return false, err
	}
	resp, err := http.ReadResponse(c.br, nil)
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return true, nil
}

func (c *limClient) send() { _, _ = io.WriteString(c, "GET /x HTTP/1.1\r\nHost: x\r\n\r\n") }

// With the limit inside the margin the accept is exact: nothing is accepted
// that has to be closed, the connections past the limit wait in the kernel and
// are served as slots free, and the residue counter stays 0.
func TestConnLimitExactNearTheLimit(t *testing.T) {
	e, addr := startLimited(t, 5)
	lim := e.ConnLimiter()
	if lim == nil || lim.Max() != 5 {
		t.Fatalf("limiter = %v, want one of 5", lim)
	}
	var cs []*limClient
	for range 12 {
		c := limDial(t, addr)
		c.send()
		cs = append(cs, c)
	}
	var open, wait []*limClient
	for _, c := range cs {
		if ok, err := c.answered(300 * time.Millisecond); err != nil {
			t.Fatalf("a connection was closed instead of waiting: %v", err)
		} else if ok {
			open = append(open, c)
		} else {
			wait = append(wait, c)
		}
	}
	if len(open) != 5 {
		t.Fatalf("%d connections served at a limit of 5", len(open))
	}
	if n := lim.Count(); n != 5 {
		t.Fatalf("limiter count %d, want 5", n)
	}
	// Each close lets exactly one waiting connection through, until all are
	// served.
	for len(wait) > 0 {
		_ = open[0].Close()
		open = open[1:]
		got := -1
		for dl := time.Now().Add(10 * time.Second); got < 0 && time.Now().Before(dl); {
			for i, c := range wait {
				if ok, err := c.answered(5 * time.Millisecond); err != nil {
					t.Fatalf("a waiting connection was closed: %v", err)
				} else if ok {
					got = i
					break
				}
			}
		}
		if got < 0 {
			t.Fatalf("no waiting connection was served after a close (%d waiting)", len(wait))
		}
		open = append(open, wait[got])
		wait = append(wait[:got], wait[got+1:]...)
		for _, c := range wait {
			if ok, _ := c.answered(5 * time.Millisecond); ok {
				t.Fatal("two waiting connections were served for one close")
			}
		}
		if n := lim.Count(); n > 5 {
			t.Fatalf("limiter count %d above the limit", n)
		}
	}
	for _, c := range cs {
		_ = c.Close()
	}
	for dl := time.Now().Add(10 * time.Second); lim.Count() != 0 && time.Now().Before(dl); {
		time.Sleep(10 * time.Millisecond)
	}
	if n := lim.Count(); n != 0 {
		m := e.Metrics()
		t.Fatalf("limiter count %d after every connection closed (active %d, accepts via closes %d)", n, m.ActiveConnections, m.CloseCount)
	}
	if r := e.Metrics().ConnLimitRejected; r != 0 {
		t.Fatalf("ConnLimitRejected = %d on the exact path", r)
	}
}

// The residue of the multishot path: with the limit outside the margin the
// multishot accept is armed, and a connection it accepts when the limit has
// been reached meanwhile is closed at once and counted. The worker then arms
// the exact path (a headroom of 0 is inside any margin), and a connection is
// served again once a slot frees.
func TestConnLimitResidueAndRecovery(t *testing.T) {
	old := connLimitBurst
	connLimitBurst = 0 // margin 0: multishot while there is any headroom
	t.Cleanup(func() { connLimitBurst = old })

	e, addr := startLimited(t, 4)
	lim := e.ConnLimiter()
	// Take the slots behind the workers' backs: no completion has told them
	// the limit is reached.
	for range 4 {
		if !lim.TryAcquire() {
			t.Fatal("could not take a slot")
		}
	}
	c := limDial(t, addr)
	c.send()
	// Either the multishot accept completed and was closed (the residue), or
	// the worker had already armed the exact path and the connection waits.
	ok, err := c.answered(500 * time.Millisecond)
	if ok {
		t.Fatal("served at the limit")
	}
	rejected := e.Metrics().ConnLimitRejected
	if err == nil && rejected != 0 {
		t.Fatalf("ConnLimitRejected = %d but the client was not closed", rejected)
	}
	if err != nil && rejected != 1 {
		t.Fatalf("the client was closed (%v) and ConnLimitRejected = %d, want 1", err, rejected)
	}
	t.Logf("residue arm: client err=%v rejected=%d", err, rejected)
	// The worker cancels the multishot accept and arms the exact path; until
	// that has happened a connection can still be a residue. Try until one
	// waits (as it must once the exact path is armed), counting the closed ones.
	// The connections that wait, in the order they came. On a tier with
	// multishot accept the first one was the residue and is gone; on a tier
	// without it (the base tier) every accept takes the exact path from the
	// start, nothing is closed, and the first one waits with the others.
	var waiting []*limClient
	if err == nil {
		waiting = append(waiting, c)
	}
	var d *limClient
	for try := 0; try < 40; try++ {
		d = limDial(t, addr)
		d.send()
		ok, err := d.answered(300 * time.Millisecond)
		if ok {
			t.Fatal("a connection was served at the limit")
		}
		if err == nil {
			break // waiting: the exact path
		}
		rejected++
		time.Sleep(50 * time.Millisecond)
		if try == 39 {
			t.Fatal("the worker never reached the exact path")
		}
	}
	if r := e.Metrics().ConnLimitRejected; r != rejected {
		t.Fatalf("ConnLimitRejected = %d, but %d clients were closed", r, rejected)
	}
	// The other worker may still have its multishot accept armed (it has had no
	// completion, so it does not know the limit is reached): a connection that
	// lands on its listener is the residue too. Either way, every closed client
	// is counted, and every client that is not closed waits.
	waiting = append(waiting, d)
	d2 := limDial(t, addr)
	d2.send()
	if ok, err := d2.answered(300 * time.Millisecond); ok {
		t.Fatal("a connection was served at the limit")
	} else if err != nil {
		rejected++
	} else {
		waiting = append(waiting, d2)
	}
	if r := e.Metrics().ConnLimitRejected; r != rejected {
		t.Fatalf("ConnLimitRejected = %d, but %d clients were closed", r, rejected)
	}
	// Each slot that frees serves exactly one of the waiting connections (which
	// one is up to the kernel: the workers listen on their own sockets).
	external := int64(4)
	for served := 1; served <= len(waiting); served++ {
		lim.Release()
		external--
		var got int
		for dl := time.Now().Add(10 * time.Second); got < served && time.Now().Before(dl); {
			got = 0
			for _, w := range waiting {
				if w.answeredBefore {
					got++
				} else if ok, err := w.answered(20 * time.Millisecond); err != nil {
					t.Fatalf("a waiting connection was closed: %v", err)
				} else if ok {
					w.answeredBefore = true
					got++
				}
			}
		}
		if got != served {
			t.Fatalf("after %d release(s) %d of the waiting connections were served, want %d", served, got, served)
		}
	}
	for _, w := range waiting {
		_ = w.Close()
	}
	for range external {
		lim.Release()
	}
	for dl := time.Now().Add(10 * time.Second); lim.Count() != 0 && time.Now().Before(dl); {
		time.Sleep(10 * time.Millisecond)
	}
	if n := lim.Count(); n != 0 {
		t.Fatalf("limiter count %d at the end", n)
	}
}

// The slot of Config.MaxConns across the hand-off: a refused adoption (the
// descriptor outside the table) and one onto an occupied slot each give it
// back exactly once.
func TestLimiterSlotAcrossTheAdoptRefusals(t *testing.T) {
	fd, other := socketPairFDs(t)
	defer func() { _ = unix.Close(other) }()
	w := newRefusalWorker()
	w.limiter = limit.New(2)
	w.limiter.TryAcquire()
	w.conns = make([]*connState, fd) // the descriptor is one past the table
	w.attachAdoptedFD(fd, engine.Carryover{RemoteAddr: "127.0.0.1:7"})
	if n := w.limiter.Count(); n != 0 {
		t.Fatalf("a refused adoption left the count at %d, want 0", n)
	}

	fd2, other2 := socketPairFDs(t)
	defer func() { _ = unix.Close(other2) }()
	defer func() { _ = unix.Close(fd2) }()
	w.conns = make([]*connState, fd2+1)
	w.conns[fd2] = &connState{}
	w.limiter.TryAcquire()
	w.attachAdoptedFD(fd2, engine.Carryover{RemoteAddr: "127.0.0.1:8"})
	if n := w.limiter.Count(); n != 0 {
		t.Fatalf("an adoption onto an occupied slot left the count at %d, want 0", n)
	}
}
