//go:build postgres && pgceiling

package postgres_test

// celeris#1637 against a real PostgreSQL: on a fresh pool, two calls made at
// the same moment against a role at CONNECTION LIMIT 1. PostgreSQL counts a
// backend that is still starting against the limit, so both logins can be
// refused; one of the two calls must dial again and both must succeed, one
// after the other. The server needs no low max_connections (the role's limit
// is the one hit): CI runs this test on every supported version against the
// conformance service (drivers.yml), with CELERIS_PG_CEILING_DSN set to it.
//
//	CELERIS_PG_CEILING_DSN=postgres://celeris:celeris@127.0.0.1:5432/celeristest?sslmode=disable \
//	  go test -tags 'postgres pgceiling' -run TestFirstCallsRefusedTogether1637 -v ./test/conformance/postgres/

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris/driver/postgres"
)

// TestFirstCallsRefusedTogether1637 runs the exact shape of the issue 500
// times: 5 lanes, each with its own role at CONNECTION LIMIT 1, run 100
// rounds one after the other. A round opens a fresh pool WithMaxOpen(4),
// makes two simultaneous calls of SELECT 1 FROM pg_sleep(0.3), and closes the
// pool. No error of any kind is allowed from either call. The lanes run at
// the same time so that 500 rounds of 0.6 s take about a minute; each lane's
// role has its own limit, so the lanes do not refuse each other.
func TestFirstCallsRefusedTogether1637(t *testing.T) {
	const lanes, rounds = 5, 100
	dsn := ceilingDSN(t)
	a := ceilingAdmin(t, dsn)
	var mu sync.Mutex
	var slow, fast []time.Duration // per round, the call that waited and the one that did not
	var wg sync.WaitGroup
	for lane := range lanes {
		role := fmt.Sprintf("celeris_first_1637_%d", lane)
		ceilingRole(t, a, role, 1)
		roleDSN := dsnAs(t, dsn, role, "ceiling")
		wg.Go(func() {
			for round := range rounds {
				if t.Failed() {
					return
				}
				p, err := postgres.Open(roleDSN, postgres.WithMaxOpen(4), postgres.WithApplication(role))
				if err != nil {
					t.Errorf("lane %d round %d: open: %v", lane, round, err)
					return
				}
				start := make(chan struct{})
				var calls sync.WaitGroup
				errs := make([]error, 2)
				durs := make([]time.Duration, 2)
				for i := range 2 {
					calls.Go(func() {
						<-start
						ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
						defer cancel()
						s := time.Now()
						_, errs[i] = p.ExecContext(ctx, "SELECT 1 FROM pg_sleep(0.3)")
						durs[i] = time.Since(s)
					})
				}
				close(start)
				calls.Wait()
				_ = p.Close()
				for i, err := range errs {
					if err != nil {
						t.Errorf("lane %d round %d: call %d failed after %v: %v (the other call: %v after %v)",
							lane, round, i, durs[i].Round(time.Millisecond), err, errs[1-i], durs[1-i].Round(time.Millisecond))
					}
				}
				mu.Lock()
				slow = append(slow, max(durs[0], durs[1]))
				fast = append(fast, min(durs[0], durs[1]))
				mu.Unlock()
				// The next round starts from no session of the role: a
				// closed pool's backends leave shortly after the close.
				if err := waitRoleGone(a, role); err != nil {
					t.Errorf("lane %d round %d: %v", lane, round, err)
					return
				}
			}
		})
	}
	wg.Wait()
	pct := func(d []time.Duration, q float64) time.Duration {
		if len(d) == 0 {
			return 0
		}
		s := append([]time.Duration(nil), d...)
		sort.Slice(s, func(i, j int) bool { return s[i] < s[j] })
		return s[int(q*float64(len(s)-1))].Round(time.Millisecond)
	}
	t.Logf("%d rounds: the first call %v median (max %v); the second %v median (min %v, max %v)",
		len(slow), pct(fast, 0.5), pct(fast, 1), pct(slow, 0.5), pct(slow, 0), pct(slow, 1))
	if len(slow) != lanes*rounds && !t.Failed() {
		t.Fatalf("%d rounds ran, want %d", len(slow), lanes*rounds)
	}
}

// waitRoleGone waits until the server has no backend of role, starting ones
// included. It returns an error rather than failing the test: it runs on the
// lanes' goroutines.
func waitRoleGone(a *postgres.Pool, role string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for {
		var n int
		if err := a.QueryRow(ctx, "SELECT count(*)::int FROM pg_stat_activity WHERE usename = $1", role).Scan(&n); err != nil {
			return fmt.Errorf("count the sessions of %s: %w", role, err)
		}
		if n == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%d sessions of %s still on the server after 20 s", n, role)
		case <-time.After(10 * time.Millisecond):
		}
	}
}
