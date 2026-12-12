//go:build linux

package celeris_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// TestShutdownTimeoutNoHandlerAfterAbandon forces the order of celeris#1573's
// late-write defect: connections reach the listener of a worker (loop) that is
// stuck in an inline handler, before the shutdown's deadline, and the stuck
// handler is released only after the Start call has returned. After the
// abandon at the deadline no handler may start: no request those connections
// sent is served, and no byte reaches their clients.
//
// Two workers (the least Config accepts), so a connection can land on either.
// After the stall begins sixteen connections are made, each sending GET /probe.
// Those that land on the free worker are answered before the deadline, as
// usual. Those that land on the stuck worker's listener wait: on io_uring at
// the base tier (no DEFER_TASKRUN) the kernel completes the armed accept while
// the worker is stuck, so the connection is accepted before the abandon and is
// in no table the abandon walks; on epoll it waits in the listen socket's
// queue. The chance that none of the sixteen lands on the stuck worker is
// 2^-16, and then the cell fails as not exercised. Where RLIMIT_MEMLOCK funds
// one io_uring worker only (a runner's 8 MiB) every connection waits.
//
// What counts as late is counted on the server's side, by the time of each
// handler's start and return against the return of the Start call
// (probeLog): a handler that started after the return, or a response that a
// handler finished writing after it, is a violation; a response the server
// wrote before the return and the client read after it is not.
//
// A cell that did not exercise its case fails: the stuck handler must be
// inside before the connections are made, at least one of them must be left
// waiting at the deadline, the Start call must return at the deadline with the
// handler still inside.
func TestShutdownTimeoutNoHandlerAfterAbandon(t *testing.T) {
	const conns = 16
	cells := []stallCell{
		{"epoll", celeris.Epoll, false},
		{"io_uring", celeris.IOUring, false},
		{"adaptive", celeris.Adaptive, false},
	}
	for _, cell := range cells {
		t.Run(cell.name, func(t *testing.T) {
			var (
				entered = make(chan struct{}, 4)
				release = make(chan struct{})
				plog    = newProbeLog()
			)
			released := false
			let := func() {
				if !released {
					released = true
					close(release)
				}
			}
			t.Cleanup(let)
			mk := func(addr string) *celeris.Server {
				s := celeris.New(celeris.Config{Engine: cell.eng, Addr: addr, Workers: 2, ShutdownTimeout: stallTimeout})
				s.GET("/ping", func(c *celeris.Context) error { return c.String(200, "ok") })
				s.GET("/hang", func(c *celeris.Context) error {
					entered <- struct{}{}
					select {
					case <-release:
					case <-time.After(stallHold):
					}
					return c.String(200, "late-hang")
				})
				s.GET("/probe", func(c *celeris.Context) error { return plog.handle(c, "late-probe") })
				return s
			}
			var (
				s      *celeris.Server
				addr   string
				cancel context.CancelFunc
				done   chan error
			)
			for until := time.Now().Add(15 * time.Second); ; {
				addr = freeAddr(t)
				s = mk(addr)
				var ctx context.Context
				ctx, cancel = context.WithCancel(context.Background())
				done = make(chan error, 1)
				plog.reset()
				go func() {
					err := s.StartWithContext(ctx)
					plog.markReturned()
					done <- err
				}()
				err := waitDrainOrderReady(addr, done)
				if err == nil {
					break
				}
				cancel()
				if isRingENOMEM(err) && time.Now().Before(until) {
					time.Sleep(10 * time.Millisecond)
					continue
				}
				t.Fatalf("%s: the server did not start: %v", cell.name, err)
			}
			t.Cleanup(cancel)
			if info := s.EngineInfo(); info == nil {
				t.Fatal("no engine info")
			} else if w := info.Metrics.Workers; w < 1 || w > 4 {
				t.Fatalf("not exercised: %d workers", w)
			} else {
				t.Logf("%s: %d workers", cell.name, w)
			}

			// A worker gets stuck in /hang.
			a, err := net.Dial("tcp", addr)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = a.Close() }()
			if _, err := a.Write([]byte("GET /hang HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(10 * time.Second):
				t.Fatal("not exercised: the /hang handler never started")
			}

			// The connections the defect is about: made, and their request
			// sent, while one worker is stuck.
			ks := make([]*probeConn, conns)
			for i := range ks {
				c, err := net.Dial("tcp", addr)
				if err != nil {
					t.Fatalf("not exercised: connection %d: %v", i, err)
				}
				defer func() { _ = c.Close() }()
				ks[i] = &probeConn{c: c, br: bufio.NewReader(c), id: i}
				if _, err := c.Write([]byte("GET /probe?i=" + strconv.Itoa(i) + " HTTP/1.1\r\nHost: x\r\n\r\n")); err != nil {
					t.Fatalf("not exercised: connection %d: %v", i, err)
				}
			}
			time.Sleep(300 * time.Millisecond) // the free worker answers its share; the kernel takes the rest
			waiting := classifyAnswered(ks, 300*time.Millisecond)
			answered := conns - len(waiting)
			if len(waiting) == 0 {
				t.Fatalf("not exercised: all %d connections were answered before the deadline, none waited on the stuck worker", conns)
			}

			begin := time.Now()
			cancel()
			var startErr error
			select {
			case startErr = <-done:
			case <-time.After(stallHold + 10*time.Second):
				t.Fatal("the Start call never returned")
			}
			took := time.Since(begin)
			if startErr != nil {
				t.Fatalf("Start returned %v", startErr)
			}
			if took > stallMax {
				t.Fatalf("not exercised: the Start call returned after %v, not at the deadline", took)
			}
			select {
			case <-release:
				t.Fatal("not exercised: the handler was released before the return")
			default:
			}
			ranAtReturn := plog.count()

			// After the return: the stuck handler returns, and the worker unwinds.
			let()
			time.Sleep(1500 * time.Millisecond) // past the engines' 250 ms send-drain floor
			var bytesToWaiting, openWaiting, violations int
			var sample []byte
			for _, k := range waiting {
				_ = k.c.SetReadDeadline(time.Now().Add(2 * time.Second))
				b, rerr := io.ReadAll(k.br)
				bytesToWaiting += len(b)
				if len(b) > 0 && sample == nil {
					sample = b
				}
				if ne, ok := rerr.(net.Error); ok && ne.Timeout() {
					openWaiting++
				}
				// Bytes are late only when the handler that made them finished
				// after the return (or none ran): a response the server wrote
				// before the return and the client read after it is not.
				if len(b) > 0 {
					if why := plog.lateBytes(k.id); why != "" {
						violations++
						t.Errorf("connection %d: %d bytes reached its client, and %s: %q", k.id, len(b), why, trimForLog(b))
					}
				}
			}
			_ = a.SetReadDeadline(time.Now().Add(2 * time.Second))
			gotA, _ := io.ReadAll(a)
			lateStarts, endedAfter := plog.lateStarts(), plog.endedAfterReturn()
			t.Logf("%s: %d of %d connections answered before the deadline, %d waiting; Start returned after %v with %d /probe handlers started; after the return %d more started and %d returned (writes after the return); the waiting clients read %d bytes in all (%q), %d late; %d left open; the stuck request's client read %q",
				cell.name, answered, conns, len(waiting), took.Round(10*time.Millisecond), ranAtReturn,
				lateStarts, endedAfter, bytesToWaiting, trimForLog(sample), violations, openWaiting, trimForLog(gotA))
			if lateStarts != 0 {
				t.Errorf("%d /probe handlers started after the Start call had returned (after the abandon)", lateStarts)
			}
			if openWaiting != 0 {
				t.Errorf("%d connections made while a worker was stuck were left open (no EOF or reset after the engine unwound): their descriptors were not closed", openWaiting)
			}
			if strings.Contains(string(gotA), "late-") {
				t.Errorf("the late response of the stuck handler reached its client: %q", trimForLog(gotA))
			}
		})
	}
}

// probeConn is a client connection of the abandon tests with the reader that
// holds what it has read of the responses, and its number (the i of its
// request, which names its handler's record in a probeLog).
type probeConn struct {
	c  net.Conn
	br *bufio.Reader
	id int
}

// probeLog is the server's side of the abandon tests: for each request
// (GET /probe?i=N) when its handler started and returned, and what its write
// returned, against the time the Start call returned. The clock is the test
// process's, so the comparison needs no ordering between the goroutines but
// the lock.
type probeLog struct {
	mu         sync.Mutex
	returnedAt time.Time // zero until the Start call has returned
	recs       map[string]*probeRec
}

type probeRec struct {
	started, ended time.Time // ended is zero while the handler runs
	werr           error     // what the handler's write call returned
}

func newProbeLog() *probeLog { return &probeLog{recs: map[string]*probeRec{}} }

func (p *probeLog) reset() {
	p.mu.Lock()
	p.returnedAt = time.Time{}
	p.recs = map[string]*probeRec{}
	p.mu.Unlock()
}

// markReturned is called by the goroutine of the Start call as it returns.
func (p *probeLog) markReturned() {
	p.mu.Lock()
	p.returnedAt = time.Now()
	p.mu.Unlock()
}

// handle is the /probe handler: it answers body and records itself.
func (p *probeLog) handle(c *celeris.Context, body string) error {
	rec := &probeRec{started: time.Now()}
	id := c.Query("i")
	p.mu.Lock()
	p.recs[id] = rec
	p.mu.Unlock()
	err := c.String(200, "%s", body)
	p.mu.Lock()
	rec.werr = err
	rec.ended = time.Now()
	p.mu.Unlock()
	return err
}

// count is how many handlers have started.
func (p *probeLog) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.recs)
}

// lateStarts is how many handlers started after the Start call returned.
func (p *probeLog) lateStarts() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, r := range p.recs {
		if !p.returnedAt.IsZero() && r.started.After(p.returnedAt) {
			n++
		}
	}
	return n
}

// lateStartsBelow is lateStarts for the requests numbered below n.
func (p *probeLog) lateStartsBelow(n int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	late := 0
	for id, r := range p.recs {
		if i, err := strconv.Atoi(id); err == nil && i < n && !p.returnedAt.IsZero() && r.started.After(p.returnedAt) {
			late++
		}
	}
	return late
}

// endedAfterReturn is how many handlers returned (so wrote, or had their write
// discarded) after the Start call returned.
func (p *probeLog) endedAfterReturn() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, r := range p.recs {
		if !p.returnedAt.IsZero() && r.ended.After(p.returnedAt) {
			n++
		}
	}
	return n
}

// lateBytes says why bytes that reached the client of connection id are late,
// or "" when the handler finished its write before the Start call returned
// (the client merely read it afterwards).
func (p *probeLog) lateBytes(id int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.recs[strconv.Itoa(id)]
	switch {
	case r == nil:
		return "no handler ran for it"
	case p.returnedAt.IsZero():
		return "the Start call had not returned"
	case r.started.After(p.returnedAt):
		return "its handler started " + r.started.Sub(p.returnedAt).String() + " after the Start call returned"
	case r.ended.IsZero() || r.ended.After(p.returnedAt):
		return "its handler returned after the Start call returned (write error " + errString(r.werr) + ")"
	}
	return ""
}

func errString(err error) string {
	if err == nil {
		return "nil"
	}
	return err.Error()
}

// classifyAnswered gives every connection until wait from now to deliver a
// complete HTTP response, and returns the ones that did not (the ones still
// waiting on a stuck worker). A connection whose response arrived is left
// readable and open.
func classifyAnswered(ks []*probeConn, wait time.Duration) (waiting []*probeConn) {
	until := time.Now().Add(wait)
	for _, k := range ks {
		_ = k.c.SetReadDeadline(until)
	}
	for _, k := range ks {
		resp, err := http.ReadResponse(k.br, nil)
		if err != nil {
			waiting = append(waiting, k)
			continue
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	return waiting
}

func trimForLog(b []byte) string {
	if len(b) > 120 {
		return string(b[:120]) + "..."
	}
	return string(b)
}
