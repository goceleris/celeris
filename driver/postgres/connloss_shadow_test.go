package postgres

// The shadow plain client of the rst=true cells (celeris#1673).
//
// Beside each driver call of a cell that closes with a reset, the same fake
// server code serves one extra plain net.Conn client, with no driver in it: it
// does the startup, sends one query, and reads with a 2 s deadline. The server
// does for it what it does for the driver: reads the request, waits the cell's
// delay, writes the partial reply, sets linger 0 and closes. The client records
// whether its read ended promptly with the reset (or the close) or by its
// deadline, and the bytes it read. A deadline is a miss: a socket that has no
// driver received no reset. The misses are counted
// even when the driver's call does not hang, and one summary line is logged at
// the end of the test when the count is not zero.
//
// The shadow has its own listener (so that its connection is not mistaken for
// the driver's in the socket table and in the server's numbering of accepted
// connections) and runs in a goroutine that the test joins right after the
// driver's call returned, so it outlives no iteration. It asserts nothing about
// the driver's call. It costs one connection, the startup and one query round
// trip per rst=true iteration, run beside the driver's call.

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	// arShadowWait is how long the plain client waits for the reset after its query.
	arShadowWait = 2 * time.Second
	// arShadowSetup bounds the dial and the startup, so that a join never reaches
	// the watchdog of the driver's call.
	arShadowSetup = time.Second
)

// arShadowResult is what the plain client saw.
type arShadowResult struct {
	setupErr error         // the dial or the startup failed: no query was sent
	n        int           // bytes read after the query
	err      error         // what the read ended with
	took     time.Duration // from the query to the end of the read
	missed   bool          // the read ended by its deadline
}

func (r arShadowResult) String() string {
	switch {
	case r.setupErr != nil:
		return fmt.Sprintf("setup failed, no query sent: %v", r.setupErr)
	case r.missed:
		return fmt.Sprintf("MISSED: the read ended by its %v deadline, %d bytes read, no reset or close delivered", arShadowWait, r.n)
	}
	return fmt.Sprintf("reset delivered after %v: %d bytes read, then %v", r.took.Round(10*time.Microsecond), r.n, r.err)
}

// arShadow is one running plain client.
type arShadow struct {
	log  *hangLog // the fake server's events for the plain client
	done chan arShadowResult
}

// startArShadow serves a plain client from a fake server built from cfg (the
// driver's cell configuration) and starts it. The result is read with result.
func startArShadow(t *testing.T, cfg arCfg, exec bool, wait time.Duration) *arShadow {
	sh := &arShadow{log: newHangLog(), done: make(chan arShadowResult, 1)}
	cfg.rec, cfg.shadow, cfg.cap = sh.log, true, nil
	var served atomic.Int32
	addr := startFakePG(t, arServer(t, cfg, &served))
	go func() { sh.done <- arShadowRun(addr, exec, wait) }()
	return sh
}

// result waits for the plain client: it ends within arShadowSetup plus wait.
func (s *arShadow) result() arShadowResult { return <-s.done }

func arShadowRun(addr string, exec bool, wait time.Duration) (res arShadowResult) {
	c, err := net.DialTimeout("tcp", addr, arShadowSetup/2)
	if err != nil {
		return arShadowResult{setupErr: err}
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(arShadowSetup))
	startup := []byte{0, 0, 0, 0, 0, 3, 0, 0}
	startup = append(startup, "user\x00u\x00database\x00d\x00\x00"...)
	binary.BigEndian.PutUint32(startup, uint32(len(startup)))
	if _, err := c.Write(startup); err != nil {
		return arShadowResult{setupErr: err}
	}
	for {
		typ, _, err := readMsg(c)
		if err != nil {
			return arShadowResult{setupErr: err}
		}
		if typ == 'Z' {
			break
		}
	}
	q := "SELECT g FROM t"
	if exec {
		q = "UPDATE t SET x = 1"
	}
	start := time.Now()
	_ = c.SetDeadline(start.Add(wait))
	if err := writeMsg(c, 'Q', append([]byte(q), 0)); err != nil {
		return arShadowResult{setupErr: err}
	}
	buf := make([]byte, 16<<10)
	for {
		n, err := c.Read(buf)
		res.n += n
		if err != nil {
			res.err, res.took = err, time.Since(start)
			res.missed = errors.Is(err, os.ErrDeadlineExceeded)
			return res
		}
	}
}

// connlossCount counts over the whole run of the package's tests, for the one
// line TestZZConnLossCounters prints: the driver calls of the rst=true cells of
// TestConnLossPartialReadyIsError, those that ended by their context (repaired or
// failing), the plain client connections, their misses, and the repaired calls.
var connlossCount struct {
	driverCalls, driverHangs, shadowConns, shadowMisses, repaired atomic.Int64
	// The replay clients (connloss_replay_test.go): connections that sent the
	// driver's request, misses, and the ones that could not start, by arm.
	replayPieceConns, replayPieceMisses, replayWholeConns, replayWholeMisses, replaySetupErrs atomic.Int64
}

// arShadowStats counts, for one run of a test, the plain clients that missed
// their reset, the ones that could not start, and the calls the repair let pass.
type arShadowStats struct {
	runs, setupErrs, misses, repairs, replayMisses atomic.Int32
	mu                                             sync.Mutex
	first                                          []string
}

func (s *arShadowStats) note(label string, iter int, r arShadowResult) {
	s.runs.Add(1)
	switch {
	case r.setupErr != nil:
		s.setupErrs.Add(1)
	case r.missed:
		s.misses.Add(1)
	default:
		return
	}
	s.mu.Lock()
	if len(s.first) < 5 {
		s.first = append(s.first, fmt.Sprintf("%s iter %d", label, iter))
	}
	s.mu.Unlock()
}

// summary is the one line logged at the end of the test; empty when there is
// nothing to say.
func (s *arShadowStats) summary() string {
	m, e, r, rm := s.misses.Load(), s.setupErrs.Load(), s.repairs.Load(), s.replayMisses.Load()
	if m == 0 && e == 0 && r == 0 && rm == 0 {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return fmt.Sprintf("SHADOW plain client: %d of %d resets missed within %v, %d could not start; driver calls passed by the repair: %d; replay client misses: %d; first: %s",
		m, s.runs.Load(), arShadowWait, e, r, rm, strings.Join(s.first, ", "))
}
