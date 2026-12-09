package postgres

// celeris#1212, the unset case: with no connect_timeout in the DSN the dial and
// the startup have a default budget (10 s); connect_timeout=0 written in the DSN
// keeps the libpq meaning, no client-side timeout. The tests lower the default
// through testHookDefaultConnectTimeout so they do not wait 10 s.

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// dsnForms returns the DSN of srv written both ways, with extra appended
// ("connect_timeout=1" or "").
func dsnForms(t *testing.T, srv *stalledPG, extra string) map[string]DSN {
	t.Helper()
	host, port, _ := net.SplitHostPort(srv.addr)
	kv := "host=" + host + " port=" + port + " user=u dbname=d sslmode=disable"
	url := "postgres://u@" + host + ":" + port + "/d?sslmode=disable"
	if extra != "" {
		kv += " " + extra
		url += "&" + extra
	}
	out := map[string]DSN{}
	for name, raw := range map[string]string{"keyvalue": kv, "url": url} {
		d, err := ParseDSN(raw)
		if err != nil {
			t.Fatal(err)
		}
		out[name] = d
	}
	return out
}

func lowerDefaultConnectTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	testHookDefaultConnectTimeout.Store(&d)
	t.Cleanup(func() { testHookDefaultConnectTimeout.Store(nil) })
}

// No connect_timeout in the DSN, a context without a deadline, a server that
// accepts and never answers: the dial fails after the default, on every dial path
// and for both DSN forms. (Main: for ever.)
func TestStartupIsBoundedByTheDefaultConnectTimeout1212(t *testing.T) {
	const def = 300 * time.Millisecond
	lowerDefaultConnectTimeout(t, def)
	for _, m := range startupDialModes {
		for _, form := range []string{"keyvalue", "url"} {
			t.Run(m.name+"/"+form, func(t *testing.T) {
				t.Parallel()
				srv := startStalledPG(t, "silent")
				dsn := dsnForms(t, srv, "")[form]
				elapsed, err := dialWithin(t, 2*time.Second, func() (*pgConn, error) {
					return m.dial(t, context.Background(), dsn)
				})
				t.Logf("%s/%s: %v after %v", m.name, form, err, elapsed.Round(10*time.Millisecond))
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("error %v does not match context.DeadlineExceeded", err)
				}
				if !strings.Contains(err.Error(), "startup timed out") {
					t.Errorf("error %q does not say that the startup timed out", err)
				}
				if !strings.Contains(err.Error(), "default connect_timeout 300ms; set connect_timeout=0 for none") {
					t.Errorf("error %q does not say that the default bound it, and how to turn it off", err)
				}
				if elapsed < def/2 {
					t.Errorf("returned after %v, before the default of %v", elapsed, def)
				}
			})
		}
	}
}

// The pool's acquire path, through Open with a DSN that has no connect_timeout.
func TestPoolAcquireIsBoundedByTheDefaultConnectTimeout1212(t *testing.T) {
	lowerDefaultConnectTimeout(t, 300*time.Millisecond)
	srv := startStalledPG(t, "silent")
	host, port, _ := net.SplitHostPort(srv.addr)
	p, err := Open("postgres://u@" + host + ":" + port + "/d?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	done := make(chan error, 1)
	go func() { done <- p.Ping(context.Background()) }()
	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("Ping error %v does not match context.DeadlineExceeded", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Ping is still blocked after 2s: a DSN without connect_timeout has no default bound")
	}
	if n := p.Stats().Open; n != 0 {
		t.Errorf("the pool holds %d conns after the failed dial, want 0", n)
	}
}

// connect_timeout=0 written in the DSN is the libpq "no timeout": the driver sets
// no bound, only the caller's context ends the dial (here a deadline of 900 ms,
// three times the lowered default). A connect_timeout that is set wins over the
// default, either way round.
func TestExplicitConnectTimeoutOverridesTheDefault1212(t *testing.T) {
	lowerDefaultConnectTimeout(t, 300*time.Millisecond)
	for _, tc := range []struct {
		name  string
		extra string
		// wantDriver is whether the driver's own bound ends the dial; ctxFor is
		// the caller's deadline.
		wantDriver bool
		ctxFor     time.Duration
	}{
		{"zero-is-unbounded", "connect_timeout=0", false, 900 * time.Millisecond},
		{"one-second-beats-the-default", "connect_timeout=1", true, 3 * time.Second},
	} {
		for _, m := range startupDialModes {
			for _, form := range []string{"keyvalue", "url"} {
				t.Run(tc.name+"/"+m.name+"/"+form, func(t *testing.T) {
					t.Parallel()
					srv := startStalledPG(t, "silent")
					dsn := dsnForms(t, srv, tc.extra)[form]
					// The start is read before the context's own timer starts, so a
					// pause of the runner between the two cannot shorten elapsed
					// (#1659); the parallel subtests make such a pause likely.
					start := time.Now()
					ctx, cancel := context.WithTimeout(context.Background(), tc.ctxFor)
					defer cancel()
					dl, _ := ctx.Deadline()
					_, err := dialWithin(t, 4*time.Second, func() (*pgConn, error) {
						return m.dial(t, ctx, dsn)
					})
					elapsed := time.Since(start)
					early := time.Until(dl)
					t.Logf("%s: %v after %v", t.Name(), err, elapsed.Round(10*time.Millisecond))
					if !tc.wantDriver && early > 0 {
						t.Errorf("returned %v before the ctx deadline with %q, and no driver bound was set", early, err)
					}
					if !errors.Is(err, context.DeadlineExceeded) {
						t.Fatalf("error %v does not match context.DeadlineExceeded", err)
					}
					driver := strings.Contains(err.Error(), "startup timed out")
					if driver && strings.Contains(err.Error(), "default connect_timeout") {
						t.Errorf("error %q blames the default, but connect_timeout was written in the DSN", err)
					}
					if tc.wantDriver && (!driver || elapsed < 800*time.Millisecond || elapsed > 2*time.Second) {
						t.Errorf("returned after %v with %q: want the driver's bound of the explicit connect_timeout=1, not the default (300 ms)", elapsed, err)
					}
					if !tc.wantDriver && (driver || elapsed < 800*time.Millisecond) {
						t.Errorf("returned after %v with %q: connect_timeout=0 was bounded by the driver", elapsed, err)
					}
				})
			}
		}
	}
}

// The DSN parser tells an absent connect_timeout from a written one, and the
// budget is worked out from that: written N is N seconds, written 0 is none,
// absent is the default (10 s); in a DSN built in code, zero is "not set" and a
// negative value is "no timeout".
func TestEffectiveConnectTimeout1212(t *testing.T) {
	for _, tc := range []struct {
		dsn       string
		want      time.Duration
		isDefault bool
	}{
		{"host=h user=u", defaultConnectTimeout, true},
		{"postgres://u@h/d", defaultConnectTimeout, true},
		{"host=h user=u connect_timeout=0", 0, false},
		{"postgres://u@h/d?connect_timeout=0", 0, false},
		{"host=h user=u connect_timeout=3", 3 * time.Second, false},
		{"postgres://u@h/d?connect_timeout=7", 7 * time.Second, false},
	} {
		d, err := ParseDSN(tc.dsn)
		if err != nil {
			t.Fatal(err)
		}
		got, isDef := d.Options.effectiveConnectTimeout()
		if got != tc.want || isDef != tc.isDefault {
			t.Errorf("%q: budget %v (default %v), want %v (default %v)", tc.dsn, got, isDef, tc.want, tc.isDefault)
		}
	}
	if defaultConnectTimeout != 10*time.Second {
		t.Errorf("the default is %v, want 10 s", defaultConnectTimeout)
	}
	if got, def := (Options{}).effectiveConnectTimeout(); got != defaultConnectTimeout || !def {
		t.Errorf("Options{}: %v (default %v)", got, def)
	}
	if got, def := (Options{ConnectTimeout: -1}).effectiveConnectTimeout(); got != 0 || def {
		t.Errorf("Options{ConnectTimeout: -1}: %v (default %v), want no timeout", got, def)
	}
	if got, _ := (Options{ConnectTimeout: 2 * time.Second}).effectiveConnectTimeout(); got != 2*time.Second {
		t.Errorf("Options{ConnectTimeout: 2s}: %v", got)
	}
}

// The default reaches the TCP connect: net.Dialer.Timeout is the budget, not the
// raw ConnectTimeout. (A host that drops connection attempts would otherwise hold
// a dial with no connect_timeout for the operating system's connect timeout, one to
// two minutes, because the startup timer is armed only after the connect returns;
// loopback connects at once, so only the dialer's value shows it.)
func TestDialerTimeoutIsTheBudget1212(t *testing.T) {
	for _, tc := range []struct {
		dsn  string
		want time.Duration
	}{
		{"host=h user=u", defaultConnectTimeout},
		{"postgres://u@h/d", defaultConnectTimeout},
		{"host=h user=u connect_timeout=0", 0},
		{"host=h user=u connect_timeout=4", 4 * time.Second},
		{"postgres://u@h/d?connect_timeout=6", 6 * time.Second},
	} {
		d, err := ParseDSN(tc.dsn)
		if err != nil {
			t.Fatal(err)
		}
		if dialer, _ := beginDial(d.Options); dialer.Timeout != tc.want {
			t.Errorf("%q: dialer timeout %v, want %v", tc.dsn, dialer.Timeout, tc.want)
		}
	}
	lowerDefaultConnectTimeout(t, 250*time.Millisecond)
	d, _ := ParseDSN("host=h user=u")
	if dialer, _ := beginDial(d.Options); dialer.Timeout != 250*time.Millisecond {
		t.Errorf("with the default lowered to 250 ms the dialer timeout is %v", dialer.Timeout)
	}
}
