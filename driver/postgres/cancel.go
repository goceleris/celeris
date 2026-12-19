package postgres

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"reflect"
	"sync/atomic"
	"time"
)

// cancelRequestCode is the magic int32 that identifies a CancelRequest, from
// the PostgreSQL v3 protocol docs (80877102 = (1234 << 16) | 5678).
const cancelRequestCode int32 = 80877102

// buildCancelRequest produces the 16-byte CancelRequest payload:
//
//	int32 length=16, int32 code=cancelRequestCode, int32 pid, int32 secret.
//
// Exposed for testing.
func buildCancelRequest(pid, secret int32) []byte {
	buf := make([]byte, 16)
	binary.BigEndian.PutUint32(buf[0:4], 16)
	binary.BigEndian.PutUint32(buf[4:8], uint32(cancelRequestCode))
	binary.BigEndian.PutUint32(buf[8:12], uint32(pid))
	binary.BigEndian.PutUint32(buf[12:16], uint32(secret))
	return buf
}

// cancelExchangeTimeout bounds the whole cancel exchange: dial, write, and the
// wait for the server to close the cancel socket. A local postmaster answers
// in well under a millisecond; a remote one in about two round trips. Expiry
// costs a reconnect, never correctness: the conn is discarded (see
// pgConn.cancelRunning). A var so the tests can shorten it.
var cancelExchangeTimeout = time.Second

// cancelDrainTimeout bounds how long a call waits, after a confirmed cancel,
// for the cancelled statement's Error + ReadyForQuery: driveDirect, and the
// ctx branch of waitForQueryRows (as wait()'s 30 s does for the other
// statements). A call whose context ended returns once the server answers the
// cancel, and at the latest this long after the cancel exchange (the
// connection is then failed and discarded). A var so the tests can shorten it.
var cancelDrainTimeout = 30 * time.Second

// errCancelUnconfirmed fails a conn whose cancel exchange did not finish. It
// reaches no caller: the statement's caller gets its own ctx error.
var errCancelUnconfirmed = errors.New("celeris-postgres: cancel request not confirmed by the server")

// errCopyCancelled fails the conn of a COPY FROM whose context ended while the
// call waited for the server's CopyInResponse (see copyFrom; when the reply and
// the context are both ready the select may take the context, so the reply may
// already have arrived). It reaches no caller: the call returns its context's
// error.
var errCopyCancelled = errors.New("celeris-postgres: COPY FROM cancelled while waiting for the server's CopyInResponse; connection closed")

// sendCancelRequest dials a fresh short-lived TCP connection to addr,
// transmits a CancelRequest and waits for the server to close the socket.
// Does not use the event loop.
//
// The wait is what makes a cancel safe to follow with another statement. A
// backend ignores a cancel only while it is idle, so a cancel that reaches it
// after the cancelled statement ended, while it runs the NEXT statement on the
// same conn, fails that innocent statement with SQLSTATE 57014. The server
// process that reads the cancel packet sends SIGINT to the backend and only
// then exits, which closes the socket (REL_14 processCancelRequest, REL_18
// ProcessCancelRequestPacket), so once the socket is closed the signal is
// already pending in the backend, which consumes it before it starts a
// statement the client sends afterwards (PostgreSQL's command loop checks for
// interrupts right after it reads a command and before it clears
// DoingCommandRead, which is how a cancel that arrives while idle is dropped).
// Behind a pooler the close says only what the pooler does with it (PgBouncer
// forwards the cancel over a server connection of its own).
//
// ctx is not used: the exchange outlives the context whose expiry started it.
// It returns nil only when the server closed the socket (EOF or reset) within
// cancelExchangeTimeout; any other outcome (dial or write error, deadline)
// is an error, and the caller must then assume a cancel may still be in
// flight.
func sendCancelRequest(_ context.Context, addr *net.TCPAddr, pid, secret int32) error {
	deadline := time.Now().Add(cancelExchangeTimeout)
	d := net.Dialer{Deadline: deadline}
	conn, err := d.Dial("tcp", addr.String())
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(deadline)
	if _, err = conn.Write(buildCancelRequest(pid, secret)); err != nil {
		return err
	}
	// The server sends nothing back: it processes the request and closes
	// the socket, which reads as EOF. A reset (PgBouncer closes the cancel
	// socket of a client it has no session for that way) is the same
	// answer: the peer closed after it took the request, nothing of ours
	// is left in flight on this socket.
	var buf [64]byte
	for {
		_, err = conn.Read(buf[:])
		if err == io.EOF || isConnReset(err) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// cancelRunning is what every ctx.Done branch runs before it waits for the
// cancelled statement: it sends the CancelRequest and returns once the
// exchange finished. It runs on the caller's goroutine and the statement's
// method does not return before it does, so Pool.release and database/sql's
// putConn only ever see the conn after the exchange, and the next statement
// cannot be written before then.
//
// It reports whether the conn may be reused. When the exchange did not finish
// (deadline, dial or write error) a cancel may still be in flight; the conn is
// failed (closed is set, so Pool.release discards it and database/sql's
// IsValid drops it; it never reports ErrBadConn, which database/sql would
// retry on a statement that may have run) and the caller returns its ctx error.
// A conn without a BackendKeyData sends no cancel and stays usable.
func (c *pgConn) cancelRunning() bool {
	if c.pid == 0 || c.secret == 0 {
		return true
	}
	if err := sendCancelRequest(context.Background(), c.addr, c.pid, c.secret); err != nil {
		c.failAll(errCancelUnconfirmed)
		return false
	}
	return true
}

// testHookCtxWatch, when set, runs at the start of the callback of armCtxWatch,
// before it acts: a test holds a callback in flight across the end of its
// statement with it (it sleeps), or counts the callbacks that ran (each one is a
// statement whose watch could not be stopped, and so was waited for). It is nil in
// production.
var testHookCtxWatch atomic.Pointer[func()]

// testHookCtxWatchArmed, when set, runs at the end of armCtxWatch, once the
// callback is registered with the context: a test that must end the context only
// after the watch is armed (so that the callback is certain to be started, and the
// statement's end certain to wait for it) gates on it. It is nil in production.
var testHookCtxWatchArmed atomic.Pointer[func()]

// testHookReadDeadline, when set, sees every read deadline that a statement's
// context puts on the socket (the deadline of driveDirect, the "now" of the
// watch's callback, and the clear of endCtxWatch) just before it is set: a test
// that asserts a statement did, or did not, set one records them with it. It is
// nil in production.
var testHookReadDeadline atomic.Pointer[func(t time.Time)]

// setCtxReadDeadline sets the read deadline of tcp on behalf of a statement's
// context (see testHookReadDeadline).
func setCtxReadDeadline(tcp *net.TCPConn, t time.Time) {
	if h := testHookReadDeadline.Load(); h != nil {
		(*h)(t)
	}
	_ = tcp.SetReadDeadline(t)
}

// rollingReadDeadline selects how a direct conn's read wakes on the end of a
// statement's context. True: the rolling read deadline of prepareRead (now +
// ctxWatchBound before every statement's read) and the watch armed only once a read
// has timed out on it (watchPastBound). False: the context's own deadline is put on
// the socket once, and the watch is armed, when the statement starts (prepareRead),
// and no rolling deadline exists.
//
// It is true wherever driveDirect peeks at the socket without the poller (a
// non-blocking recvfrom with MSG_DONTWAIT before every blocking read, conn_unix.go
// sets tcpFd), because that peek finds a reset that a read timing out on the rolling
// deadline can leave behind. It is false where there is no peek (conn_other.go, tag
// !unix, Windows): there a read that timed out on the rolling deadline when the reply
// and the reset arrived within its last instants left the Go net poller without the
// reset (the socket stays ESTABLISHED), and a call under a context that never ends
// waited for ever (#1673). A plain var so that the tests exercise both modes on
// any platform.
var rollingReadDeadline = true

// rolling reports whether this conn takes the rolling read deadline: the mode of
// the platform (rollingReadDeadline) and a conn whose raw socket handle was read, so
// that driveDirect's MSG_DONTWAIT peek runs (tcpFd > 0). A conn on a platform with
// the peek whose handle could not be read (SyscallConn failed: tcpFd is 0) has no
// peek either, and takes the mode without the rolling deadline too. On Windows tcpFd
// is always 0, so there the answer is false whatever the variable says.
func (c *pgConn) rolling() bool {
	return rollingReadDeadline && (c.tcpFd > 0 || testRollingWithoutPeek.Load())
}

// testRollingWithoutPeek lets the tests that pin the rolling mode (withRolling) run on
// a platform that has no MSG_DONTWAIT peek (Windows: tcpFd is always 0): there rolling()
// would be false whatever rollingReadDeadline says. It is false in production.
var testRollingWithoutPeek atomic.Bool

// ctxWatchBound is how long a direct-mode statement may wait before its context is
// watched. A statement that gets its reply inside half of it never arms anything
// (no context.AfterFunc, no per-statement socket deadline); one that waits longer
// is watched exactly as before (armCtxWatch). A cancel that lands inside the bound
// is therefore noticed up to ctxWatchBound later, and a statement that finishes in
// that window returns its result; a context deadline is not delayed (see
// prepareRead). A var so the tests can change it.
var ctxWatchBound = 2 * time.Millisecond

// The read deadline of a direct conn's socket has three owners: the statement's
// context (setCtxDeadline, rollDeadline), the cancel drain and the COPY reader
// (setReadDeadline), and the watch's callback, which sets "now" through
// setCtxReadDeadline while the rolling deadline is off (the flag is false from the
// moment a statement arms its watch until it ends: nothing arms while it is on).
// Every one of them but the callback and the COPY reader's own loop goes through
// the three methods below, which is what keeps ctxWatch.rollOn true only while the
// socket really carries the rolling deadline: a flag left true after something
// cleared the deadline would leave the next statement with no wake and no watch,
// and a cancel of it would never be noticed. TestEveryReadDeadlineIsSetThroughTheMethods
// keeps it that way.

// setReadDeadline sets (or, with the zero time, clears) the read deadline of the
// socket and ends the rolling deadline.
func (c *pgConn) setReadDeadline(t time.Time) {
	c.cw.rollOn = false
	_ = c.tcp.SetReadDeadline(t)
}

// setCtxDeadline is setReadDeadline on behalf of a statement's context (it is
// seen by testHookReadDeadline).
func (c *pgConn) setCtxDeadline(t time.Time) {
	c.cw.rollOn = false
	setCtxReadDeadline(c.tcp, t)
}

// rollDeadline puts the rolling read deadline, until, on the socket.
func (c *pgConn) rollDeadline(until time.Time) {
	c.cw.rollUntil = until
	setCtxReadDeadline(c.tcp, until)
	c.cw.rollOn = true
}

// timerCtxType is the type of the context that context.WithTimeout and
// context.WithDeadline return (the standard library's *context.timerCtx),
// taken from a real one so that it cannot drift from the library.
var timerCtxType = func() reflect.Type {
	ctx, cancel := context.WithTimeout(context.Background(), time.Hour)
	cancel()
	return reflect.TypeOf(ctx)
}()

// endsAtItsDeadline reports whether ctx is exactly the standard library's timer
// context, the one WithTimeout and WithDeadline return. Such a context closes its
// Done channel at its own deadline (documented behaviour of WithDeadline), so the
// context.AfterFunc of armCtxWatch fires at the deadline and the socket's read
// deadline would only repeat it. The test is the type identity, a pointer
// comparison that allocates nothing: not an assertion on a method set, which a
// context of another type can satisfy without ever closing Done at its deadline.
// A context that wraps one (WithValue, a framework's own type) or that is a
// cancelCtx (WithTimeout under a parent whose deadline is earlier) is not one.
func endsAtItsDeadline(ctx context.Context) bool {
	return reflect.TypeOf(ctx) == timerCtxType
}

// ctxWatch is the wake of a direct conn's blocked read on the end of the
// caller's context (armCtxWatch), the design of driver/redis's and
// driver/memcached's armWake. It lives on the conn, and its callback is built
// once per conn, so that a statement allocates none of it: what a statement
// whose context can end pays is context.AfterFunc's own registration and stop.
//
// The handshake is what makes it safe. A callback that sets a read deadline in
// the past races with everything else that sets one on the same socket: the cancel
// drain of cancelDrainDirect (which sets its own, a bound), and the next statement
// on the conn. So the statement never returns, and the drain never starts,
// before settleCtxWatch has run: stop() returned true (the callback never runs
// and never will), or it returned false and the callback has been waited for
// (it has run to its end, and nothing of the context is left to touch the socket).
// Pair armCtxWatch with settleCtxWatch in one goroutine: a direct conn is pinned
// to one caller at a time.
type ctxWatch struct {
	fn   func()
	stop func() bool // non-nil from armCtxWatch to settleCtxWatch
	// ran has capacity 1: the callback signals it when it has run to its end, and
	// settleCtxWatch waits on it whenever stopping the callback failed.
	ran chan struct{}
	// fired is written by the callback before it signals ran and read after the
	// wait for ran, which orders the two: the callback set a read deadline of "now".
	fired bool
	// deadlineSet: driveDirect set the read deadline to the context's deadline
	// (it does not for a context that endsAtItsDeadline and whose watch is armed),
	// which endCtxWatch clears.
	deadlineSet bool
	// rollOn: the socket carries the rolling read deadline, rollUntil (see
	// prepareRead). Written only by setReadDeadline, setCtxDeadline (false) and
	// rollDeadline (true), on the goroutine the conn is pinned to.
	rollOn    bool
	rollUntil time.Time
}

// armCtxWatch arranges that, when ctx ends, the read deadline of the direct conn
// c becomes "now", which wakes the read of driveDirect blocked on a statement
// that is still running. It arms nothing, and costs the Done() call, for a
// context that can never end (ctx.Done() == nil: Background, a value context over
// it) and for one that has already ended (driveDirect's loop sees ctx.Err() before
// it reads). It reports whether it armed one; the caller defers endCtxWatch then.
func (c *pgConn) armCtxWatch(ctx context.Context) bool {
	if ctx.Done() == nil || ctx.Err() != nil {
		return false
	}
	w := &c.cw
	if w.fn == nil {
		tcp := c.tcp
		w.ran = make(chan struct{}, 1)
		w.fn = func() {
			if h := testHookCtxWatch.Load(); h != nil {
				(*h)()
			}
			setCtxReadDeadline(tcp, time.Now())
			w.fired = true
			select {
			case w.ran <- struct{}{}:
			default:
			}
		}
	}
	w.fired = false
	w.stop = context.AfterFunc(ctx, w.fn)
	if h := testHookCtxWatchArmed.Load(); h != nil {
		(*h)()
	}
	return true
}

// prepareRead is driveDirect's start of a statement's read (a non-startup one):
// it arranges that the read wakes if the statement waits longer than
// ctxWatchBound, and arms nothing else.
//
//   - Background: nothing can end it. A rolling deadline an earlier statement
//     left on the socket is cleared.
//   - A deadline inside the bound: the socket's read deadline is the context's
//     deadline, exactly, and endCtxWatch clears it.
//   - Anything else: the rolling read deadline (now + bound), put on the socket
//     only when less than half the bound is left of the one already there. A
//     statement that gets its reply in under half the bound never reaches it.
//
// A read that times out on the rolling deadline is handled by watchPastBound.
//
// With rolling() false none of this applies: after the Background case
// the context's own deadline (none for a stdlib timer context, whose Done closes at
// its deadline) and the watch are put in place at once, as watchPastBound does.
func (c *pgConn) prepareRead(ctx context.Context, dl time.Time, hasDL bool) {
	w := &c.cw
	if ctx == context.Background() {
		if w.rollOn {
			c.setCtxDeadline(time.Time{})
		}
		return
	}
	if !c.rolling() {
		// No rolling deadline: do at the start of the statement what watchPastBound
		// does after a first timeout, except the clear (nothing is on the socket: a
		// statement leaves none behind, and rollOn is false unless a test changed the
		// mode between two statements, which the clear below ends).
		if w.rollOn {
			c.setCtxDeadline(time.Time{})
		}
		if hasDL && !endsAtItsDeadline(ctx) {
			c.setCtxDeadline(dl)
			w.deadlineSet = true
		}
		c.armCtxWatch(ctx)
		return
	}
	now := time.Now()
	if hasDL && dl.Sub(now) < ctxWatchBound {
		c.setCtxDeadline(dl)
		w.deadlineSet = true
		return
	}
	if !w.rollOn || w.rollUntil.Sub(now) < ctxWatchBound/2 {
		c.rollDeadline(now.Add(ctxWatchBound))
	}
}

// watchPastBound is driveDirect's reaction to a read that timed out on the rolling
// deadline with the context alive and its deadline not reached: the statement has
// waited past the bound, so from here it is watched as a statement was before the
// bound existed. The socket's deadline is settled first (the context's own
// deadline, except for a stdlib timer context, whose Done closes at its deadline,
// or none), the watch armed second: a context that ends after that runs the
// callback, which sets a read deadline of "now" and so wakes the next read, and
// one that ended before the watch was armed is seen by the ctx.Err() check at the
// top of driveDirect's loop, which is also what catches the other order (arming
// first). The order is kept because it is the one that needs no such argument.
func (c *pgConn) watchPastBound(ctx context.Context, dl time.Time, hasDL bool) {
	w := &c.cw
	if hasDL && !endsAtItsDeadline(ctx) {
		c.setCtxDeadline(dl)
		w.deadlineSet = true
	} else {
		c.setCtxDeadline(time.Time{})
	}
	c.armCtxWatch(ctx)
}

// settleCtxWatch ends the wake armed by armCtxWatch; it does nothing if none is
// armed. When the callback could not be stopped, the context has ended and the
// callback has been started on a goroutine of its own: it is waited for, so that
// it cannot set a deadline after this returns, whether that would be in the cancel
// drain that follows or in the next statement on the conn. A deadline it set is
// left in place (cancelDrainDirect replaces it, endCtxWatch clears it).
func (c *pgConn) settleCtxWatch() {
	w := &c.cw
	if w.stop == nil {
		return
	}
	stop := w.stop
	w.stop = nil
	if !stop() {
		<-w.ran
	}
}

// endCtxWatch is driveDirect's deferred end of a statement's context: it settles
// the callback and clears the read deadline the statement or the callback set, so
// that the socket is left without one (a conn that is closed is left alone).
func (c *pgConn) endCtxWatch() {
	c.settleCtxWatch()
	w := &c.cw
	if (w.deadlineSet || w.fired) && !c.closed.Load() {
		c.setCtxDeadline(time.Time{})
	}
	w.deadlineSet, w.fired = false, false
}
