//go:build postgres && pgceiling

package postgres_test

// The Pool at the server's connection limit (celeris#1585), against a real
// PostgreSQL started with a LOW max_connections (the CI step starts one with
// -c max_connections=20; .github/scripts/pg-ceiling.sh). The build tag keeps
// these out of the other conformance runs, whose server has the default
// limit; with the tag set, a missing DSN fails the run (it never skips).
//
//	CELERIS_PG_CEILING_DSN=postgres://celeris:celeris@127.0.0.1:5433/celeristest?sslmode=disable \
//	  go test -tags 'postgres pgceiling' -run TestCeiling -v ./test/conformance/postgres/
//
// The DSN's user must be a superuser (the image's POSTGRES_USER is): it may
// use every one of the server's slots, creates the test roles and counts
// sessions in pg_stat_activity.

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goceleris/celeris/driver/postgres"
)

const envCeilingDSN = "CELERIS_PG_CEILING_DSN"

func ceilingDSN(t *testing.T) string {
	t.Helper()
	dsn := strings.TrimSpace(os.Getenv(envCeilingDSN))
	if dsn == "" {
		t.Fatalf("%s is not set: the pgceiling tests need a server with a low max_connections (they never skip)", envCeilingDSN)
	}
	return dsn
}

// dsnAs returns dsn with its user and password replaced.
func dsnAs(t *testing.T, dsn, user, password string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(user, password)
	return u.String()
}

// ceilingAdmin opens a one-connection superuser pool, kept open for the whole
// test so it never needs a slot the test filled.
func ceilingAdmin(t *testing.T, dsn string) *postgres.Pool {
	t.Helper()
	a, err := postgres.Open(dsn, postgres.WithMaxOpen(1), postgres.WithApplication("celeris_ceiling_admin"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var maxConns string
	if err := a.QueryRow(ctx, "SHOW max_connections").Scan(&maxConns); err != nil {
		t.Fatalf("admin: %v", err)
	}
	t.Logf("server max_connections = %s", maxConns)
	return a
}

func adminExec(t *testing.T, a *postgres.Pool, sql string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := a.ExecContext(ctx, sql); err != nil {
		t.Fatalf("admin %q: %v", sql, err)
	}
}

// sessions counts the server's client sessions with the given filter.
func sessions(t *testing.T, a *postgres.Pool, where string, arg string) int {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var n int
	if err := a.QueryRow(ctx, "SELECT count(*)::int FROM pg_stat_activity WHERE backend_type = 'client backend' AND coalesce(state, '') <> 'starting' AND "+where+" = $1", arg).Scan(&n); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	return n
}

// waitSessions waits until no session of other remains (a closed pool's
// backends leave the server shortly after the close).
func waitNoSessions(t *testing.T, a *postgres.Pool, where, arg string) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for sessions(t, a, where, arg) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("sessions with %s = %s still open after 15 s", where, arg)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// ceilingRole creates a NOSUPERUSER login role with the given CONNECTION
// LIMIT (a superuser ignores a role's limit) and drops it at the end.
func ceilingRole(t *testing.T, a *postgres.Pool, name string, limit int) {
	t.Helper()
	adminExec(t, a, "DROP ROLE IF EXISTS "+name)
	adminExec(t, a, fmt.Sprintf("CREATE ROLE %s LOGIN NOSUPERUSER PASSWORD 'ceiling' CONNECTION LIMIT %d", name, limit))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = a.ExecContext(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = '"+name+"'")
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := a.ExecContext(ctx, "DROP ROLE IF EXISTS "+name); err == nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
}

// load runs n goroutines that each run query in a loop until stop is closed,
// and counts the calls that succeed and fail.
type load struct {
	ok, failed atomic.Int64
	first      atomic.Value
	wg         sync.WaitGroup
	stop       chan struct{}
}

func runLoad(p *postgres.Pool, n int, query string) *load {
	l := &load{stop: make(chan struct{})}
	for i := 0; i < n; i++ {
		l.wg.Add(1)
		go func() {
			defer l.wg.Done()
			for {
				select {
				case <-l.stop:
					return
				default:
				}
				ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
				_, err := p.ExecContext(ctx, query)
				cancel()
				if err != nil {
					l.failed.Add(1)
					l.first.CompareAndSwap(nil, err.Error())
				} else {
					l.ok.Add(1)
				}
			}
		}()
	}
	return l
}

func (l *load) end(t *testing.T) {
	t.Helper()
	close(l.stop)
	l.wg.Wait()
	t.Logf("load: %d calls ok, %d failed", l.ok.Load(), l.failed.Load())
	if l.failed.Load() != 0 {
		t.Fatalf("%d calls failed under the server's limit; first: %v", l.failed.Load(), l.first.Load())
	}
}

// waitCount waits until count() reaches want, failing above most at any read.
// It logs the count and the pool's Stats every second while it waits.
func waitCount(t *testing.T, what string, p *postgres.Pool, count func() int, want, most int, within time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(within)
	next := time.Now().Add(time.Second)
	got := count()
	for got < want {
		if time.Now().After(next) {
			st := p.Stats()
			t.Logf("%s: %d (want %d); pool open %d, idle %d, in use %d", what, got, want, st.Open, st.Idle, st.InUse)
			next = next.Add(time.Second)
		}
		if got > most {
			t.Fatalf("%s = %d, above %d", what, got, most)
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s = %d after %v, want %d", what, got, within, want)
		}
		time.Sleep(20 * time.Millisecond)
		got = count()
	}
	if got > most {
		t.Fatalf("%s = %d, above %d", what, got, most)
	}
	return got
}

// TestCeilingFortyAgainstTwenty is the issue's run: 40 concurrent queries
// through a pool of MaxOpen 40 against max_connections=20. Before the change
// 20 of them failed at once with SQLSTATE 53300; now all succeed, and the pool
// never asks for more than the server has.
func TestCeilingFortyAgainstTwenty(t *testing.T) {
	dsn := ceilingDSN(t)
	a := ceilingAdmin(t, dsn)
	var maxConns int
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	if err := a.QueryRow(ctx, "SELECT current_setting('max_connections')::int").Scan(&maxConns); err != nil {
		cancel()
		t.Fatal(err)
	}
	cancel()
	if maxConns > 20 {
		t.Fatalf("server max_connections = %d: these tests need a server started with -c max_connections=20", maxConns)
	}
	const app = "celeris_ceiling_a"
	p, err := postgres.Open(dsn, postgres.WithMaxOpen(40), postgres.WithApplication(app))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = p.Close()
		waitNoSessions(t, a, "application_name", app)
	}()
	var wg sync.WaitGroup
	var ok, failed atomic.Int64
	errs := map[string]int{}
	var mu sync.Mutex
	start := time.Now()
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			_, err := p.ExecContext(ctx, "SELECT pg_sleep(1)")
			if err != nil {
				failed.Add(1)
				mu.Lock()
				errs[err.Error()]++
				mu.Unlock()
				return
			}
			ok.Add(1)
		}()
	}
	wg.Wait()
	el := time.Since(start)
	st := p.Stats()
	t.Logf("40 concurrent SELECT pg_sleep(1), MaxOpen 40, max_connections %d: ok %d, failed %d, %v, pool open %d", maxConns, ok.Load(), failed.Load(), el.Round(time.Millisecond), st.Open)
	for e, n := range errs {
		t.Logf("  %dx %s", n, e)
	}
	if failed.Load() != 0 {
		t.Fatalf("%d of 40 failed", failed.Load())
	}
	if st.Open > maxConns {
		t.Fatalf("pool open %d, above max_connections %d", st.Open, maxConns)
	}
	if st.Open < 2 {
		t.Fatalf("pool open %d: the run did not reach the server's limit", st.Open)
	}
}

// TestCeilingGrowsWhenARoleLimitIsRaised: a role with CONNECTION LIMIT 3
// (SQLSTATE 53300, "too many connections for role"), 12 callers in a loop:
// the pool holds 3; ALTER ROLE raises the limit to 6 while the load runs (it
// applies to the next connection, no restart), and the pool grows to 6.
func TestCeilingGrowsWhenARoleLimitIsRaised(t *testing.T) {
	dsn := ceilingDSN(t)
	a := ceilingAdmin(t, dsn)
	const role = "celeris_ceiling_b"
	ceilingRole(t, a, role, 3)
	p, err := postgres.Open(dsnAs(t, dsn, role, "ceiling"), postgres.WithMaxOpen(12), postgres.WithApplication(role))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = p.Close()
		waitNoSessions(t, a, "usename", role)
	}()
	count := func() int { return sessions(t, a, "usename", role) }
	l := runLoad(p, 12, "SELECT pg_sleep(0.02)")
	waitCount(t, "sessions at CONNECTION LIMIT 3", p, count, 3, 3, 15*time.Second)
	time.Sleep(500 * time.Millisecond)
	if n := count(); n != 3 {
		t.Fatalf("sessions = %d at CONNECTION LIMIT 3", n)
	}
	raised := time.Now()
	adminExec(t, a, "ALTER ROLE "+role+" CONNECTION LIMIT 6")
	waitCount(t, "sessions after the limit rose to 6", p, count, 6, 6, 15*time.Second)
	t.Logf("the pool reached 6 connections %v after the limit rose", time.Since(raised).Round(time.Millisecond))
	time.Sleep(300 * time.Millisecond)
	if n := count(); n > 6 {
		t.Fatalf("sessions = %d at CONNECTION LIMIT 6", n)
	}
	l.end(t)
}

// TestCeilingGrowsWhenAnotherClientLeaves: max_connections itself (SQLSTATE
// 53300, "sorry, too many clients already"). Another client holds 14 of the 20
// slots; the pool under load gets what is left; when that client closes 6 of
// its connections the pool grows into them.
func TestCeilingGrowsWhenAnotherClientLeaves(t *testing.T) {
	dsn := ceilingDSN(t)
	a := ceilingAdmin(t, dsn)
	var maxConns int
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := a.QueryRow(ctx, "SELECT current_setting('max_connections')::int").Scan(&maxConns); err != nil {
		t.Fatal(err)
	}
	// Two holder pools, so that one can be closed whole: 8 + 6 connections,
	// each pinned by an open transaction.
	hold := func(app string, n int) (*postgres.Pool, []*postgres.Tx) {
		h, err := postgres.Open(dsn, postgres.WithMaxOpen(n), postgres.WithApplication(app))
		if err != nil {
			t.Fatal(err)
		}
		var txs []*postgres.Tx
		for i := 0; i < n; i++ {
			tx, err := h.BeginTx(ctx, nil)
			if err != nil {
				t.Fatalf("holder %s: %v", app, err)
			}
			txs = append(txs, tx)
		}
		return h, txs
	}
	h1, tx1 := hold("celeris_ceiling_hold1", 8)
	defer func() {
		for _, tx := range tx1 {
			_ = tx.Rollback()
		}
		_ = h1.Close()
	}()
	h2, tx2 := hold("celeris_ceiling_hold2", 6)
	const app = "celeris_ceiling_b2"
	// Every client session on the server now (the admin, the holders and
	// anything else connected), counted by the server.
	var others int
	if err := a.QueryRow(ctx, "SELECT count(*)::int FROM pg_stat_activity WHERE backend_type = 'client backend' AND coalesce(application_name, '') <> $1", app).Scan(&others); err != nil {
		t.Fatal(err)
	}
	room := maxConns - others
	if room < 2 {
		t.Fatalf("max_connections %d with %d other sessions leaves %d for the pool", maxConns, others, room)
	}
	p, err := postgres.Open(dsn, postgres.WithMaxOpen(16), postgres.WithApplication(app))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = p.Close()
		waitNoSessions(t, a, "application_name", app)
	}()
	count := func() int { return sessions(t, a, "application_name", app) }
	l := runLoad(p, 16, "SELECT pg_sleep(0.02)")
	waitCount(t, "pool sessions with the server full", p, count, room, room, 15*time.Second)
	time.Sleep(500 * time.Millisecond)
	if n := count(); n != room {
		t.Fatalf("pool sessions = %d, want %d (max_connections %d, %d held by others)", n, room, maxConns, others)
	}
	freed := time.Now()
	for _, tx := range tx2 {
		_ = tx.Rollback()
	}
	_ = h2.Close()
	grown := waitCount(t, "pool sessions after the other client closed 6", p, count, room+6, room+6, 15*time.Second)
	t.Logf("max_connections %d, %d held by others: the pool held %d, then grew to %d %v after 6 slots were freed", maxConns, others, room, grown, time.Since(freed).Round(time.Millisecond))
	l.end(t)
}

// TestCeilingNothingObtainableReturnsTheError: a role with CONNECTION LIMIT 0
// gets no connection at all; with none open, the server's error comes back at
// once, for one call and for 16 at once. The 16 dials are in flight together
// (each a TCP connect and a SCRAM exchange before the server refuses it), so a
// refusal that sees the others in flight waits for their outcome (a
// connection being opened counts as open), and the last one finds nothing
// open and returns every caller the refusal. The bound: the slowest of those
// dials plus at most one dial a probe starts; asserted as 5 s, well under the
// calls' 30 s context. (driver/internal/async's
// TestCeilingAllDialsInFlightAreRefused forces the overlap with a fake
// server.)
func TestCeilingNothingObtainableReturnsTheError(t *testing.T) {
	dsn := ceilingDSN(t)
	a := ceilingAdmin(t, dsn)
	const role = "celeris_ceiling_c"
	ceilingRole(t, a, role, 0)
	p, err := postgres.Open(dsnAs(t, dsn, role, "ceiling"), postgres.WithMaxOpen(8))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	check := func(err error, el time.Duration) {
		t.Helper()
		var pgErr *postgres.PGError
		if !errors.As(err, &pgErr) || pgErr.Code != "53300" {
			t.Fatalf("err = %v, want the server's SQLSTATE 53300", err)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v: waited for the context, want the error at once", err)
		}
		if el > 5*time.Second {
			t.Fatalf("the error took %v, want it at once", el)
		}
	}
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err = p.ExecContext(ctx, "SELECT 1")
	check(err, time.Since(start))
	t.Logf("one call: %v in %v", err, time.Since(start).Round(time.Millisecond))

	p16, err := postgres.Open(dsnAs(t, dsn, role, "ceiling"), postgres.WithMaxOpen(16))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p16.Close() }()
	var wg sync.WaitGroup
	errs := make([]error, 16)
	durs := make([]time.Duration, 16)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := time.Now()
			_, errs[i] = p16.ExecContext(ctx, "SELECT 1")
			durs[i] = time.Since(s)
		}()
	}
	wg.Wait()
	var hi time.Duration
	for i := range errs {
		check(errs[i], durs[i])
		hi = max(hi, durs[i])
	}
	t.Logf("16 calls at once: each got SQLSTATE 53300, the slowest in %v", hi.Round(time.Millisecond))
	if st := p16.Stats(); st.Open != 0 {
		t.Fatalf("pool open %d, want 0", st.Open)
	}
}

// TestCeilingContextEndsWhileWaiting: a role with CONNECTION LIMIT 1, its one
// connection held by an open transaction of the same pool; a call with a 1 s
// context is refused at once (53300), waits at the ceiling, and returns at
// once when its context ends: the error matches the context's error and the
// server's refusal.
func TestCeilingContextEndsWhileWaiting(t *testing.T) {
	dsn := ceilingDSN(t)
	a := ceilingAdmin(t, dsn)
	const role = "celeris_ceiling_d"
	ceilingRole(t, a, role, 1)
	p, err := postgres.Open(dsnAs(t, dsn, role, "ceiling"), postgres.WithMaxOpen(4))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = p.Close()
		waitNoSessions(t, a, "usename", role)
	}()
	bg, cancelBG := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancelBG()
	tx, err := p.BeginTx(bg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback() }()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	start := time.Now()
	_, err = p.ExecContext(ctx, "SELECT 1")
	el := time.Since(start)
	var pgErr *postgres.PGError
	if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &pgErr) || pgErr.Code != "53300" {
		t.Fatalf("err = %v, want the context's error and the server's SQLSTATE 53300", err)
	}
	if !strings.HasPrefix(err.Error(), "celeris/pool: acquire blocked and timed out") {
		t.Fatalf("err = %q, want the MaxOpen time-out family", err)
	}
	if el < 900*time.Millisecond || el > 1500*time.Millisecond {
		t.Fatalf("returned after %v, want at the context's end (1 s)", el)
	}
	t.Logf("returned after %v (context 1 s): %v", el.Round(time.Millisecond), err)
}

// TestCeilingCloseReturnsErrPoolClosed: a call waiting for a connection when
// the Pool closes gets ErrPoolClosed (errors.Is), whether it waits at the
// server's limit (a role's CONNECTION LIMIT 1, MaxOpen 4) or at MaxOpen (1, on
// a role with no limit), and no session of the role is left on the server
// once the call holding the only connection ends. The session count passes on
// main too (a connection opened after Close was closed when it came back): the
// test's check is errors.Is; that no dial happens after Close is shown by the
// async test TestCeilingCloseReturnsTheDriversError's dial count.
func TestCeilingCloseReturnsErrPoolClosed(t *testing.T) {
	dsn := ceilingDSN(t)
	a := ceilingAdmin(t, dsn)
	for _, arm := range []struct {
		name, role     string
		limit, maxOpen int
	}{
		{"waiting at the server's limit", "celeris_ceiling_e", 1, 4},
		{"queued at MaxOpen", "celeris_ceiling_f", -1, 1},
	} {
		t.Run(arm.name, func(t *testing.T) {
			ceilingRole(t, a, arm.role, arm.limit)
			p, err := postgres.Open(dsnAs(t, dsn, arm.role, "ceiling"), postgres.WithMaxOpen(arm.maxOpen))
			if err != nil {
				t.Fatal(err)
			}
			bg, cancelBG := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancelBG()
			tx, err := p.BeginTx(bg, nil)
			if err != nil {
				t.Fatal(err)
			}
			waitc := make(chan error, 1)
			go func() {
				_, err := p.ExecContext(bg, "SELECT 1")
				waitc <- err
			}()
			time.Sleep(500 * time.Millisecond)
			closed := time.Now()
			_ = p.Close()
			if arm.maxOpen == 1 {
				// Queued at MaxOpen: its turn comes when the transaction's
				// connection comes back.
				time.Sleep(200 * time.Millisecond)
				_ = tx.Rollback()
			}
			var werr error
			select {
			case werr = <-waitc:
			case <-time.After(10 * time.Second):
				t.Fatal("the waiting call did not return within 10 s of Close")
			}
			el := time.Since(closed)
			if !errors.Is(werr, postgres.ErrPoolClosed) {
				t.Fatalf("waiting call err = %v, want postgres.ErrPoolClosed", werr)
			}
			if arm.maxOpen != 1 {
				if el > time.Second {
					t.Fatalf("the call waiting at the server's limit returned %v after Close, want at once (the health check runs)", el)
				}
				_ = tx.Rollback()
			}
			t.Logf("waiting call returned %v after Close: %v", el.Round(time.Millisecond), werr)
			waitNoSessions(t, a, "usename", arm.role)
		})
	}
}
