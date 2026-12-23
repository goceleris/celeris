package postgres

// The replay clients of the rst=true cells (celeris#1673).
//
// The shadow client (connloss_shadow_test.go) is a plain net.Conn that sends one
// simple query and reads with a 2 s deadline; it has never missed a reset while
// the driver's call hung. It is not the driver's request, and it does not read as
// the driver reads. A replay client is: started beside the driver's call, in the
// same iteration, it dials another listener of the same fake server code with the
// driver's own dialer, does the driver's startup (the message built by the
// driver's own StartupState), and then sends the driver's EXACT requests: the fake
// server hands each request it reads from the driver's connection (up to its
// Query or Sync, one write of the driver) to the replay at once, and the replay
// writes the same bytes to its own connection. It reads the reply of each request
// the way the driver does, up to its ReadyForQuery; the request whose reply ends
// in an error (the cut) is the one that is measured. The server does for the
// replay what it does for the driver: the same cell, the same delay, then the
// partial reply, linger 0 and a close. A replay that misses the reset where the
// driver does, at a like rate, makes it the environment; one that never misses
// while the driver hangs makes it the driver.
//
// Two arms run beside each other, each on its own listener:
//
//   - piece: the read pattern of the driver's direct conn (pgConn.driveDirect with
//     prepareRead, watchPastBound, armCtxWatch and endCtxWatch of cancel.go). One
//     16 KiB buffer, read pieces as they arrive; before the first read of a request
//     a ROLLING read deadline of ctxWatchBound (2 ms) is put on the socket
//     (net.Conn.SetReadDeadline); a read that times out on it with the context
//     alive clears the deadline and arms a context.AfterFunc that sets the
//     deadline to "now" when the 5 s context ends; the next read has no deadline.
//     Every carrier of the cell reads like this on Windows and macOS (a pool on an
//     engine with no synchronous round trip dials direct); on Linux the loop
//     carrier reads through the epoll loop, which the replay does not copy.
//   - whole: the same bytes and the same dial, but the reply is read with one read
//     deadline (the context's) set before the first request and never touched, and
//     no rolling deadline: the shadow's way of reading, with the driver's request.
//     It differs from the shadow in the request bytes (extended protocol batches
//     and transaction statements, the driver's startup parameters), the 5 s bound
//     and the dial.
//
// A miss is a read that ended by the 5 s context deadline: no reset or close
// reached the socket. A miss is counted and printed, and fails nothing.

import (
	"context"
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

	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
)

type arReplayMode int

const (
	arReplayPiece arReplayMode = iota
	arReplayWhole
)

func (m arReplayMode) String() string {
	if m == arReplayPiece {
		return "piece"
	}
	return "whole"
}

// arCapture hands the requests the driver's connection sends, as the fake server
// reads them, to the replay clients that subscribed: a request is the messages up
// to a Query or a Sync (what the fake server answers at), as the raw bytes of one
// write. Terminate is not passed on. The startup message is not among them (the
// replay builds it).
type arCapture struct {
	mu     sync.Mutex
	cur    []byte
	subs   []chan []byte
	closed bool
}

// subscribe returns the channel the requests of the connection arrive on; it is
// closed by finish, after the requests already sent. Subscribe before the call.
func (c *arCapture) subscribe() chan []byte {
	ch := make(chan []byte, 64)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		close(ch)
		return ch
	}
	c.subs = append(c.subs, ch)
	return ch
}

func (c *arCapture) add(typ byte, body []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || typ == protocol.MsgTerminate {
		return
	}
	c.cur = append(c.cur, typ)
	c.cur = binary.BigEndian.AppendUint32(c.cur, uint32(len(body)+4))
	c.cur = append(c.cur, body...)
	if typ == protocol.MsgQuery || typ == protocol.MsgSync {
		g := c.cur
		c.cur = nil
		for _, ch := range c.subs {
			select {
			case ch <- g:
			default: // a subscriber 64 requests behind: the connection of a cell sends a handful
			}
		}
	}
}

// finish ends the stream: the driver's connection is over, or its call returned.
func (c *arCapture) finish() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	for _, ch := range c.subs {
		close(ch)
	}
}

// arReplayResult is what one replay client saw.
type arReplayResult struct {
	setupErr error         // the dial, the startup or an earlier request failed: the last request was not sent
	sent     int           // requests written
	n        int           // bytes read after the last request
	pieces   []int         // the sizes of those reads, in order
	rolls    int           // reads that ended on the rolling deadline with the context alive (piece arm)
	err      error         // what the read ended with
	took     time.Duration // from the write of the last request to the end of the read
	missed   bool          // the read ended by the context's deadline
}

func (r arReplayResult) String() string {
	switch {
	case r.setupErr != nil:
		return fmt.Sprintf("setup failed after %d requests, last request not sent: %v", r.sent, r.setupErr)
	case r.missed:
		return fmt.Sprintf("MISSED: the read ended by its %v deadline, %d bytes read in pieces %v, %d rolling-deadline timeouts, no reset or close delivered", arCallTimeout, r.n, r.pieces, r.rolls)
	}
	return fmt.Sprintf("reset delivered after %v: %d bytes read in pieces %v, %d rolling-deadline timeouts, then %v", r.took.Round(10*time.Microsecond), r.n, r.pieces, r.rolls, r.err)
}

// arReplay is one running replay client.
type arReplay struct {
	mode arReplayMode
	log  *hangLog
	done chan arReplayResult
	res  arReplayResult
}

// startArReplays starts the replay clients of one iteration, beside the driver's
// call: each has its own listener served by the fake server code of the cell, and
// takes the driver's requests from capt as the driver's server reads them.
func startArReplays(t *testing.T, cfg arCfg, capt *arCapture, car arCarrier) []*arReplay {
	var rps []*arReplay
	for _, m := range []arReplayMode{arReplayPiece, arReplayWhole} {
		rp := &arReplay{mode: m, log: newHangLog(), done: make(chan arReplayResult, 1)}
		c := cfg
		c.rec, c.shadow, c.cap, c.replay = rp.log, false, nil, true
		var served atomic.Int32
		addr := startFakePG(t, arServer(t, c, &served))
		in := capt.subscribe()
		go func() { rp.done <- arReplayRun(addr, car.sql, m, in) }()
		rps = append(rps, rp)
	}
	return rps
}

// joinArReplays waits for the replay clients (the caller has ended capt), counts
// them, prints the ones that missed, and returns them for the dump.
func joinArReplays(t *testing.T, label string, iter int, rps []*arReplay, stats *arShadowStats) []*arReplay {
	for _, rp := range rps {
		rp.res = <-rp.done
		cn, ms := &connlossCount.replayPieceConns, &connlossCount.replayPieceMisses
		if rp.mode == arReplayWhole {
			cn, ms = &connlossCount.replayWholeConns, &connlossCount.replayWholeMisses
		}
		if rp.res.setupErr != nil {
			connlossCount.replaySetupErrs.Add(1)
		} else {
			cn.Add(1)
			if rp.res.missed {
				ms.Add(1)
			}
		}
		if rp.res.missed {
			stats.replayMisses.Add(1)
			t.Logf("REPLAY MISS %s iter %d: replay client (%s): %s", label, iter, rp.mode, rp.res.String())
		}
	}
	return rps
}

// arRd is the read side of a replay client: the state the driver keeps on its conn.
type arRd struct {
	tcp *net.TCPConn
	ctx context.Context
	dl  time.Time
	buf []byte
	// piece arm: the rolling deadline state of ctxWatch (cancel.go).
	piece     bool
	rollOn    bool
	rollUntil time.Time
	pend      []byte // bytes read and not yet parsed into messages
}

// sawZ feeds bytes to the message scanner and reports whether a complete
// ReadyForQuery has been seen.
func (r *arRd) sawZ(b []byte) bool {
	r.pend = append(r.pend, b...)
	seen := false
	for len(r.pend) >= 5 {
		l := int(binary.BigEndian.Uint32(r.pend[1:5]))
		if len(r.pend) < 1+l {
			break
		}
		if r.pend[0] == protocol.BackendReadyForQuery {
			seen = true
		}
		r.pend = r.pend[1+l:]
	}
	return seen
}

// group reads the reply to one request up to its ReadyForQuery and returns true;
// when the read fails first (the cut) it records the bytes and how it ended in res
// and returns false.
func (r *arRd) group(res *arReplayResult) bool {
	ctx := r.ctx
	res.n, res.pieces = 0, nil
	var stop func() bool
	var ran chan struct{}
	var fired atomic.Bool
	deadlineSet := false
	if r.piece {
		// prepareRead (cancel.go): the context's deadline is far, so a rolling read
		// deadline of ctxWatchBound, put on only when less than half of the one
		// already there is left.
		now := time.Now()
		if r.dl.Sub(now) < ctxWatchBound {
			setCtxReadDeadline(r.tcp, r.dl)
			r.rollOn = false
			deadlineSet = true
		} else if !r.rollOn || r.rollUntil.Sub(now) < ctxWatchBound/2 {
			r.rollUntil = now.Add(ctxWatchBound)
			setCtxReadDeadline(r.tcp, r.rollUntil)
			r.rollOn = true
		}
		// endCtxWatch: stop the callback (wait for it when it has started) and
		// clear the deadline the statement or the callback set.
		defer func() {
			if stop != nil {
				if !stop() {
					<-ran
				}
			}
			if deadlineSet || fired.Load() {
				setCtxReadDeadline(r.tcp, time.Time{})
				r.rollOn = false
			}
		}()
	}
	for {
		if ctx.Err() != nil {
			res.err, res.missed = ctx.Err(), true
			return false
		}
		n, err := r.tcp.Read(r.buf)
		if n > 0 {
			res.n += n
			res.pieces = append(res.pieces, n)
			if r.sawZ(r.buf[:n]) {
				return true
			}
		}
		if err == nil {
			continue
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			// Only the context's end sets a deadline on the whole arm, the loop
			// reader and the startup guard; on the piece arm the rolling deadline is
			// the other owner.
			if ctx.Err() != nil || !time.Now().Before(r.dl) || !r.piece {
				res.err, res.missed = err, true
				return false
			}
			if r.rollOn {
				// watchPastBound: the statement has waited past the bound. The
				// context is a timer context, which closes Done at its deadline, so
				// the deadline is cleared, not set to the context's; the watch is
				// armed second.
				if endsAtItsDeadline(ctx) {
					setCtxReadDeadline(r.tcp, time.Time{})
				} else {
					setCtxReadDeadline(r.tcp, r.dl)
					deadlineSet = true
				}
				r.rollOn = false
				res.rolls++
				if ctx.Done() != nil && ctx.Err() == nil {
					ran = make(chan struct{}, 1)
					tcp := r.tcp
					stop = context.AfterFunc(ctx, func() {
						setCtxReadDeadline(tcp, time.Now())
						fired.Store(true)
						ran <- struct{}{}
					})
				}
				continue
			}
		}
		res.err = err
		return false
	}
}

// arReplayRun is the client: it dials with the driver's dialer, does the
// driver's startup, then sends each request that arrives on in and reads its
// reply, until a reply ends in an error: that one is the result.
func arReplayRun(addr string, sqlArm bool, mode arReplayMode, in <-chan []byte) (res arReplayResult) {
	dsnStr := lossDSN(addr)
	if sqlArm {
		dsnStr = armDSN(dsnStr)
	}
	dsn, err := ParseDSN(dsnStr)
	if err != nil {
		return arReplayResult{setupErr: err}
	}
	// The context of the driver's call: 5 s from before the dial.
	ctx, cancel := context.WithTimeout(context.Background(), arCallTimeout)
	defer cancel()
	dl, _ := ctx.Deadline()
	dialer, _ := beginDial(dsn.Options)
	raw, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return arReplayResult{setupErr: err}
	}
	tcp, ok := raw.(*net.TCPConn)
	if !ok {
		_ = raw.Close()
		return arReplayResult{setupErr: fmt.Errorf("expected *net.TCPConn, got %T", raw)}
	}
	defer func() { _ = tcp.Close() }()
	_ = tcp.SetNoDelay(true)
	r := &arRd{tcp: tcp, ctx: ctx, dl: dl, buf: make([]byte, 16<<10)}

	// The startup: the driver's own message in one write, read in 16 KiB reads
	// with no deadline of a statement's; a timer ends a startup that does not
	// come (the driver's own bound only aborts a startup that fails).
	st := &protocol.StartupState{User: dsn.User, Password: dsn.Password, Database: dsn.Database, Params: dsn.Params}
	startup := append([]byte(nil), st.Start(protocol.NewWriter())...)
	var late atomic.Bool
	guard := time.AfterFunc(arShadowSetup, func() { late.Store(true); _ = tcp.SetDeadline(time.Now()) })
	defer guard.Stop()
	if _, err := tcp.Write(startup); err != nil {
		return arReplayResult{setupErr: err}
	}
	var tmp arReplayResult
	okStartup := r.group(&tmp)
	if !guard.Stop() || late.Load() || !okStartup {
		return arReplayResult{setupErr: fmt.Errorf("startup did not complete: %v", tmp.err)}
	}
	if mode == arReplayWhole {
		// One deadline, the context's, set once and left alone.
		_ = tcp.SetReadDeadline(dl)
	}
	r.piece = mode == arReplayPiece

	for g := range in {
		start := time.Now()
		if _, err := tcp.Write(g); err != nil {
			res.setupErr = err
			return res
		}
		res.sent++
		if !r.group(&res) {
			res.took = time.Since(start)
			return res
		}
	}
	res.setupErr = fmt.Errorf("no reply of %d requests ended in an error: the fake server cut nothing", res.sent)
	return res
}

// The unit test of the grouping: it prints nothing.
func TestArReplayGroups(t *testing.T) {
	c := &arCapture{}
	ch := c.subscribe()
	c.add(protocol.MsgQuery, []byte("BEGIN\x00"))
	c.add(protocol.MsgParse, []byte("p"))
	c.add(protocol.MsgDescribe, []byte("S"))
	c.add(protocol.MsgSync, nil)
	c.add(protocol.MsgBind, []byte("b"))
	c.add(protocol.MsgExecute, []byte("e"))
	c.add(protocol.MsgSync, nil)
	c.add(protocol.MsgTerminate, nil)
	c.add(protocol.MsgBind, []byte("x"))
	c.finish()
	c.finish()
	var g [][]byte
	for b := range ch {
		g = append(g, b)
	}
	if len(g) != 3 {
		t.Fatalf("groups = %d, want 3", len(g))
	}
	if len(g[0]) != 1+4+6 || g[0][0] != protocol.MsgQuery {
		t.Errorf("group 0 = % x", g[0])
	}
	if want := (1 + 4 + 1) + (1 + 4 + 1) + 5; len(g[1]) != want {
		t.Errorf("group 1 has %d bytes, want %d", len(g[1]), want)
	}
	if g[2][len(g[2])-5] != protocol.MsgSync {
		t.Errorf("group 2 does not end with a Sync: % x", g[2])
	}
	if late := c.subscribe(); late != nil {
		if _, ok := <-late; ok {
			t.Error("a subscription after finish must be closed")
		}
	}
}

// TestArReplayClients runs both arms against the fake server's reset cell and
// checks that each sends both requests, reads the partial reply and ends in an
// error. A miss, or a reply that did not pass the rolling deadline, is logged and
// not asserted: on Windows a lost reset is the event the clients measure. It also
// renders the late socket-table snapshot.
func TestArReplayClients(t *testing.T) {
	for _, delay := range []time.Duration{0, 1200 * time.Microsecond, 6 * time.Millisecond} {
		for _, mode := range []arReplayMode{arReplayPiece, arReplayWhole} {
			capt := &arCapture{}
			in := capt.subscribe()
			capt.add(protocol.MsgQuery, []byte("BEGIN\x00"))
			capt.add(protocol.MsgQuery, []byte("SELECT g FROM t\x00"))
			capt.finish()
			var served atomic.Int32
			addr := startFakePG(t, arServer(t, arCfg{end: arRFQHdr, n: 50, rst: true, delay: delay, replay: true}, &served))
			res := arReplayRun(addr, false, mode, in)
			sum := 0
			for _, p := range res.pieces {
				sum += p
			}
			if res.setupErr != nil || res.n == 0 {
				// A setup error or a reply the reset took before any byte was read is
				// the environment (on Windows an RST discards unread data): logged, not
				// asserted, as a miss is.
				t.Logf("delay %v mode %v: no complete run: %s (%+v)", delay, mode, res.String(), res)
			} else if res.sent != 2 || sum != res.n {
				t.Errorf("delay %v mode %v: %s (%+v)", delay, mode, res.String(), res)
			}
			if res.missed {
				t.Logf("delay %v mode %v: replay MISSED: %s", delay, mode, res.String())
			}
			if mode == arReplayPiece && delay == 6*time.Millisecond && res.rolls == 0 {
				t.Logf("a reply after %v did not pass through the rolling deadline: %s", delay, res.String())
			}
		}
	}
	w := newHangWatch("unit", 1)
	w.listen = "127.0.0.1:50110"
	w.readSockets = func() (string, error) { return "", errors.New("no table") }
	late := w.takeSockets()
	out := w.render(context.DeadlineExceeded, false, hangSnap{}, late)
	if !strings.Contains(out, "late socket-table snapshot") || !strings.Contains(out, "could not be read") {
		t.Errorf("the late snapshot is not in the block:\n%s", out)
	}
}
