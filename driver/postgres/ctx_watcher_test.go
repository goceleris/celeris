package postgres

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/driver/postgres/protocol"
)

// A Pool conn in direct mode waits in a socket read that does not look at its
// context. The end of the context is made to wake it: a deadline is the socket's
// read deadline, and a cancel (with or without a deadline) sets a read deadline
// of "now" through context.AfterFunc (cancel.go, armCtxWatch). These tests use a
// backend that sends NOTHING for a statement until a CancelRequest reaches it (no
// partial reply that would wake the read), and ask that a context that ends
// mid-statement, by deadline or by cancel, ends the call with the context's error;
// that the conn is reused after a confirmed cancel exchange (and not before the
// exchange ended); and that it is discarded when the exchange is not confirmed.

// fakeSessions is what a fake backend needs to treat a CancelRequest as a real one
// does. Each conn it serves gets a key of its own (open: BackendKeyData), a
// CancelRequest is routed by the key it carries to that conn alone (deliver), and
// the conn waits for it on a channel of its own: a statement that waits for a cancel
// is cancelled by the cancel of its own conn, never by one that was sent for another
// conn (a conn the client discarded included), and a cancel that reaches the backend
// before it has read the statement is not lost: it waits in the channel and cancels
// the statement once the backend waits for one. A shared channel did neither.
//
// A backend that drops the cancels that reach it while it is idle, as a real one does
// (the stale-cancel tests need it), sets dropIdle and marks each conn busy from the
// moment it has read a statement (setBusy) until the statement's reply is written.
type fakeSessions struct {
	mu       sync.Mutex
	next     int32
	tokens   map[int32]chan struct{}
	secret   map[int32]int32
	busy     map[int32]bool
	dropIdle bool
}

// open registers a conn: its key and the channel its cancels arrive on. close it
// (deferred) when the conn ends.
func (s *fakeSessions) open() (pid, secret int32, tokens chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tokens == nil {
		s.tokens = map[int32]chan struct{}{}
		s.secret = map[int32]int32{}
		s.busy = map[int32]bool{}
	}
	s.next++
	pid, secret = 100+s.next, 7000+s.next
	tokens = make(chan struct{}, 16)
	s.tokens[pid], s.secret[pid] = tokens, secret
	return pid, secret, tokens
}

func (s *fakeSessions) close(pid int32) {
	s.mu.Lock()
	delete(s.tokens, pid)
	delete(s.secret, pid)
	delete(s.busy, pid)
	s.mu.Unlock()
}

// setBusy marks the conn as running a statement, or as idle (see dropIdle).
func (s *fakeSessions) setBusy(pid int32, busy bool) {
	s.mu.Lock()
	s.busy[pid] = busy
	s.mu.Unlock()
}

// deliver routes a CancelRequest to the conn whose key it carries, and reports
// whether there was one (a conn that has ended has none).
func (s *fakeSessions) deliver(pid, secret int32) bool {
	s.mu.Lock()
	ch, ok := s.tokens[pid]
	ok = ok && s.secret[pid] == secret
	idle := s.dropIdle && !s.busy[pid]
	s.mu.Unlock()
	if !ok {
		return false
	}
	if idle {
		return true // a cancel that reaches an idle backend is dropped
	}
	select {
	case ch <- struct{}{}:
	default:
	}
	return true
}

// cancelKey reads the key off the body of a CancelRequest (the 12 bytes after its
// length: the code, the pid and the secret).
func cancelKey(body []byte) (pid, secret int32) {
	return int32(binary.BigEndian.Uint32(body[4:8])), int32(binary.BigEndian.Uint32(body[8:12]))
}

// pushConn is a conn that can be watched for its peer closing it while the backend
// waits for a cancel, without losing a byte the peer sends meanwhile.
type pushConn struct {
	net.Conn
	pending []byte
}

func (p *pushConn) Read(b []byte) (int, error) {
	if len(p.pending) > 0 {
		n := copy(b, p.pending)
		p.pending = p.pending[n:]
		return n, nil
	}
	return p.Conn.Read(b)
}

// watchClose starts a goroutine that reads one byte of the conn: gone is closed when
// the read ends because the peer closed the conn (or it failed). stop ends the
// goroutine and puts back the byte it read, if any; call it before the next read of
// the conn.
func (p *pushConn) watchClose() (gone <-chan struct{}, stop func()) {
	g := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var b [1]byte
		n, err := p.Conn.Read(b[:])
		if n > 0 {
			p.pending = append(p.pending, b[:n]...)
		}
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			close(g)
		}
	}()
	return g, func() {
		_ = p.Conn.SetReadDeadline(time.Now())
		<-done
		_ = p.Conn.SetReadDeadline(time.Time{})
	}
}

type silentPG struct {
	addr string
	hold time.Duration // how long a cancel socket stays open; < 0: until the test ends
	// slowDelay > 0: the slow statement answers (CommandComplete) after this long
	// on its own, without waiting for a cancel.
	slowDelay time.Duration
	// splitGap > 0 (with slowDelay): CommandComplete and ReadyForQuery are sent
	// as two writes this far apart, so the client's read wakes for the first
	// alone. 0: one write carrying both.
	splitGap time.Duration
	// slowSeen receives one value each time the backend has received the statement
	// "SELECT slow", before it answers it or waits for a cancel: the moment from
	// which a test knows the statement is in flight. Buffered; a value that finds
	// it full is dropped.
	slowSeen chan struct{}
	// slowGate, when non-nil, replaces slowDelay: the slow statement answers
	// (CommandComplete, as with slowDelay) when a value is sent on slowGate (one
	// value per statement), and not before. A test that must have something happen
	// before the reply sends the value when it has.
	slowGate chan struct{}

	mu       sync.Mutex
	log      []string
	sessions int
	keys     fakeSessions
	done     chan struct{}
}

func startSilentPG(t *testing.T, hold time.Duration) *silentPG {
	t.Helper()
	f := &silentPG{hold: hold, slowSeen: make(chan struct{}, 16), done: make(chan struct{})}
	f.addr = startFakePG(t, f.serve)
	t.Cleanup(func() { close(f.done) })
	return f
}

func (f *silentPG) record(ev string) {
	f.mu.Lock()
	f.log = append(f.log, ev)
	f.mu.Unlock()
}

func (f *silentPG) index(ev string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i, e := range f.log {
		if e == ev {
			return i
		}
	}
	return -1
}

func (f *silentPG) events() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.log...)
}

func (f *silentPG) sessionCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.sessions
}

func (f *silentPG) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	c := &pushConn{Conn: conn}
	var lenBuf [4]byte
	if _, err := io.ReadFull(c, lenBuf[:]); err != nil {
		return
	}
	n := int(binary.BigEndian.Uint32(lenBuf[:]))
	if n < 8 {
		return
	}
	body := make([]byte, n-4)
	if _, err := io.ReadFull(c, body); err != nil {
		return
	}
	if n == 16 && int32(binary.BigEndian.Uint32(body[0:4])) == cancelRequestCode {
		f.record("cancel-request")
		f.keys.deliver(cancelKey(body))
		if f.hold < 0 {
			<-f.done
		} else {
			select {
			case <-time.After(f.hold):
			case <-f.done:
			}
		}
		f.record("cancel-closed")
		return
	}
	f.mu.Lock()
	f.sessions++
	f.mu.Unlock()
	pid, secret, tokens := f.keys.open()
	defer f.keys.close(pid)
	if writeAuthOK(c) != nil || writeBackendKeyData(c, pid, secret) != nil || writeReadyForQuery(c, 'I') != nil {
		return
	}
	for {
		typ, payload, err := readMsg(c)
		if err != nil || typ == protocol.MsgTerminate {
			return
		}
		if typ != protocol.MsgQuery {
			continue
		}
		q := string(bytes.TrimRight(payload, "\x00"))
		f.record("query:" + q)
		if q == "SELECT slow" {
			select {
			case f.slowSeen <- struct{}{}:
			default:
			}
		}
		if q == "SELECT slow" && (f.slowDelay > 0 || f.slowGate != nil) {
			if f.slowGate != nil {
				select {
				case <-f.slowGate:
				case <-f.done:
					return
				}
			} else {
				select {
				case <-time.After(f.slowDelay):
				case <-f.done:
					return
				}
			}
			if f.splitGap > 0 {
				_ = writeCommandComplete(c, "SELECT 1")
				select {
				case <-time.After(f.splitGap):
				case <-f.done:
					return
				}
				_ = writeReadyForQuery(c, 'I')
				for len(tokens) > 0 { // as below
					<-tokens
				}
				continue
			}
			// One write for the whole reply. Two writes are two TCP segments and
			// the blocked read may wake for the first alone (always on Windows,
			// where the portable path has no non-blocking peek; a race elsewhere):
			// the read would then return for the first part of the reply, and a
			// context cancelled meanwhile would cancel the statement before the
			// rest arrived (see TestDirectPoolCancelOfAStatementThatAnswersOnItsOwnDrainsTheReply,
			// which wants exactly that split).
			reply := append([]byte{protocol.BackendCommandComplete, 0, 0, 0, 13}, append([]byte("SELECT 1"), 0)...)
			reply = append(reply, protocol.BackendReadyForQuery, 0, 0, 0, 5, 'I')
			_, _ = c.Write(reply)
			for len(tokens) > 0 { // a cancel that reached the backend while the statement answered on its own is spent
				<-tokens
			}
			continue
		}
		if q == "SELECT slow" {
			gone, stop := c.watchClose()
			select {
			case <-tokens:
			case <-gone:
				return
			case <-f.done:
				return
			}
			stop()
			_ = writeMsg(c, protocol.BackendErrorResponse, []byte("SERROR\x00VERROR\x00C57014\x00Mcanceling statement due to user request\x00\x00"))
			_ = writeReadyForQuery(c, 'I')
			continue
		}
		_ = writeCommandComplete(c, "SELECT 1")
		_ = writeReadyForQuery(c, 'I')
	}
}

func openDirectPool(t *testing.T, addr string) *Pool {
	t.Helper()
	host, port, _ := net.SplitHostPort(addr)
	p, err := Open("postgres://u@"+host+":"+port+"/d?sslmode=disable", WithMaxOpen(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Close() })
	return p
}

// ctxEnds returns a context that ends after d by deadline or by cancel().
func ctxEnds(kind string, d time.Duration) (context.Context, context.CancelFunc) {
	if kind == "deadline" {
		return context.WithTimeout(context.Background(), d)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(d, cancel)
	return ctx, cancel
}

func runSlow(ctx context.Context, p *Pool, query bool) error {
	if !query {
		_, err := p.ExecContext(ctx, "SELECT slow")
		return err
	}
	rows, err := p.QueryContext(ctx, "SELECT slow")
	if err != nil {
		return err
	}
	for rows.Next() {
	}
	err = rows.Err()
	_ = rows.Close()
	return err
}

func TestDirectPoolEnforcesAContextEndingMidStatement(t *testing.T) {
	for _, kind := range []string{"deadline", "cancel"} {
		for _, stmt := range []string{"exec", "query"} {
			t.Run(kind+"/"+stmt, func(t *testing.T) {
				f := startSilentPG(t, 100*time.Millisecond)
				p := openDirectPool(t, f.addr)
				if _, err := p.ExecContext(context.Background(), "SELECT warm"); err != nil {
					t.Fatal(err)
				}
				ctx, cancel := ctxEnds(kind, 100*time.Millisecond)
				defer cancel()
				errc := make(chan error, 1)
				go func() { errc <- runSlow(ctx, p, stmt == "query") }()
				var err error
				select {
				case err = <-errc:
				case <-time.After(3 * time.Second):
					t.Fatal("the context ended mid-statement and the call did not return")
				}
				if want := ctx.Err(); !errors.Is(err, want) {
					t.Fatalf("err = %v, want the context's error (%v)", err, want)
				}
				if _, err := p.ExecContext(context.Background(), "SELECT next"); err != nil {
					t.Fatalf("the next statement failed: %v", err)
				}
				if got := f.sessionCount(); got != 1 {
					t.Fatalf("sessions = %d, want 1: a conn whose cancel exchange was confirmed is reused (%v)", got, f.events())
				}
				closed, next := f.index("cancel-closed"), f.index("query:SELECT next")
				if closed < 0 || next < 0 || closed > next {
					t.Fatalf("the next statement reached the backend before the cancel socket closed: %v", f.events())
				}
			})
		}
	}
}

func TestDirectPoolDiscardsTheConnWhenTheCancelIsNotConfirmed(t *testing.T) {
	old := cancelExchangeTimeout
	cancelExchangeTimeout = 150 * time.Millisecond
	t.Cleanup(func() { cancelExchangeTimeout = old })
	for _, kind := range []string{"deadline", "cancel"} {
		t.Run(kind, func(t *testing.T) {
			f := startSilentPG(t, -1)
			p := openDirectPool(t, f.addr)
			if _, err := p.ExecContext(context.Background(), "SELECT warm"); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := ctxEnds(kind, 50*time.Millisecond)
			defer cancel()
			errc := make(chan error, 1)
			go func() { errc <- runSlow(ctx, p, false) }()
			var err error
			select {
			case err = <-errc:
			case <-time.After(3 * time.Second):
				t.Fatal("the call did not return after the cancel deadline")
			}
			if want := ctx.Err(); !errors.Is(err, want) || errors.Is(err, ErrBadConn) {
				t.Fatalf("err = %v, want the context's error (%v) and not ErrBadConn", err, want)
			}
			if _, err := p.ExecContext(context.Background(), "SELECT next"); err != nil {
				t.Fatalf("the next statement failed: %v", err)
			}
			if got := f.sessionCount(); got != 2 {
				t.Fatalf("sessions = %d, want 2: the conn with a cancel possibly in flight is discarded", got)
			}
		})
	}
}

// A statement that answers on its own while its context is cancelled (the reply
// is split, so the read wakes for its first part alone): the cancel is sent, the
// drain reads the rest of the reply, the call returns the context's error and the
// conn is reused. The cancel wakes the read at 50 ms; the reply starts at 100 ms.
func TestDirectPoolCancelOfAStatementThatAnswersOnItsOwnDrainsTheReply(t *testing.T) {
	f := startSilentPG(t, 0)
	f.slowDelay = 100 * time.Millisecond
	f.splitGap = 150 * time.Millisecond
	p := openDirectPool(t, f.addr)
	if _, err := p.ExecContext(context.Background(), "SELECT warm"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(50*time.Millisecond, cancel)
	_, err := p.ExecContext(ctx, "SELECT slow")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if f.index("cancel-request") < 0 {
		t.Fatalf("no CancelRequest was sent: %v", f.events())
	}
	if _, err := p.ExecContext(context.Background(), "SELECT next"); err != nil {
		t.Fatalf("the next statement failed: %v", err)
	}
	if got := f.sessionCount(); got != 1 {
		t.Fatalf("sessions = %d, want 1: the cancel exchange was confirmed and the drain got the reply (%v)", got, f.events())
	}
}

// deadlineCtx is a context from outside package context with a Done channel of
// its own (never closed) and a deadline, like the timeout middleware's lazy
// context: Err reports the deadline from the clock.
type deadlineCtx struct {
	done chan struct{}
	dl   time.Time
}

func (c *deadlineCtx) Deadline() (time.Time, bool) { return c.dl, true }
func (c *deadlineCtx) Done() <-chan struct{}       { return c.done }
func (c *deadlineCtx) Value(any) any               { return nil }
func (c *deadlineCtx) Err() error {
	if !time.Now().Before(c.dl) {
		return context.DeadlineExceeded
	}
	return nil
}

// The deadline of a context of any type is enforced through the socket's read
// deadline, and the timeout is decided by the clock against Deadline(): a context
// whose Err() is still nil at the instant the read times out must not make the
// conn a network failure.
func TestDirectPoolEnforcesTheDeadlineOfAForeignContextAndDecidesByTheClock(t *testing.T) {
	f := startSilentPG(t, 50*time.Millisecond)
	p := openDirectPool(t, f.addr)
	if _, err := p.ExecContext(context.Background(), "SELECT warm"); err != nil {
		t.Fatal(err)
	}
	// Err stays nil, as a timer context's can for a moment after the deadline.
	ctx := &lateErrCtx{deadlineCtx{done: make(chan struct{}), dl: time.Now().Add(100 * time.Millisecond)}}
	errc := make(chan error, 1)
	go func() { _, err := p.ExecContext(ctx, "SELECT slow"); errc <- err }()
	select {
	case err := <-errc:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the deadline of a foreign context was not enforced")
	}
	if _, err := p.ExecContext(context.Background(), "SELECT next"); err != nil {
		t.Fatalf("the next statement failed: %v", err)
	}
	if got := f.sessionCount(); got != 1 {
		t.Fatalf("sessions = %d, want 1: the timeout was taken for a network failure and the conn was discarded (%v)", got, f.events())
	}
}

// lateErrCtx never reports an error from Err: only the clock says it is over.
type lateErrCtx struct{ deadlineCtx }

func (c *lateErrCtx) Err() error { return nil }
