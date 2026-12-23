package iouring

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// recTB records how a helper ends a test: Fatal and Skipf stop the caller, as
// the real ones do, with a panic the runner below recovers. The embedded nil
// testing.TB is never called.
type recTB struct {
	testing.TB
	fatal, skip bool
	msg         string
}

type endOfTest struct{}

func (r *recTB) Helper() {}
func (r *recTB) Fatal(args ...any) {
	r.fatal, r.msg = true, fmt.Sprint(args...)
	panic(endOfTest{})
}
func (r *recTB) Skipf(format string, args ...any) {
	r.skip, r.msg = true, fmt.Sprintf(format, args...)
	panic(endOfTest{})
}

func endOf(f func(tb testing.TB)) *recTB {
	r := &recTB{}
	func() {
		defer func() {
			if v := recover(); v != nil {
				if _, ok := v.(endOfTest); !ok {
					panic(v)
				}
			}
		}()
		f(r)
	}()
	return r
}

// TestConfigValidationIsNeverASkip656 pins which errors the helpers turn into
// a failure (a Config the test got wrong) and which into a skip (what a host
// cannot do): every skip reason that existed before stays a skip.
func TestConfigValidationIsNeverASkip656(t *testing.T) {
	validation := fmt.Errorf("config validation: %w", errors.New("workers must be >= 2 if set, got 1"))
	for _, tc := range []struct {
		name   string
		format string
		args   []any
		fail   bool
	}{
		{"New refused workers 1", "New: %v", []any{validation}, true},
		{"New refused workers 1, adaptive wrapping", "adaptive.New unsupported here: %v", []any{fmt.Errorf("create io_uring: %w", validation)}, true},
		{"the error as a string", "%s", []any{fmt.Sprintf("iouring engine unavailable: %v", validation)}, true},
		{"the error is an argument the format does not print", "iouring engine unavailable", []any{validation}, true},
		{"a second bad value", "New: %v", []any{errors.New("config validation: bufferSize must be >= 4096 if set, got 1")}, true},
		{"ring ENOMEM", "New: %v", []any{errors.New("io_uring_setup: cannot allocate memory")}, false},
		{"no io_uring tier", "iouring engine unavailable: %v", []any{errors.New("io_uring not available on this system")}, false},
		{"no multishot receive", "io_uring tier=base: no multishot receive", nil, false},
		{"memlock funds fewer workers", "RLIMIT_MEMLOCK funds %d io_uring workers, the test needs %d", []any{1, 4}, false},
		{"Listen error", "engine never bound: Listen returned %v", []any{errors.New("ring setup: cannot allocate memory")}, false},
		{"a nil error argument", "New: %v", []any{error(nil)}, false},
		{"validation named without the colon", "the config validation suite is not run here", nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := endOf(func(tb testing.TB) { skipHost(tb, tc.format, tc.args...) })
			if r.fatal != tc.fail || r.skip == tc.fail {
				t.Fatalf("skipHost: fatal=%v skip=%v (%q), want fail=%v", r.fatal, r.skip, r.msg, tc.fail)
			}
			if !tc.fail && r.msg != fmt.Sprintf(tc.format, tc.args...) {
				t.Fatalf("skip message %q is not the caller's %q: the CI skip accounting reads it", r.msg, fmt.Sprintf(tc.format, tc.args...))
			}
			if tc.fail && !strings.Contains(r.msg, configValidationText) {
				t.Fatalf("failure message %q does not carry the error", r.msg)
			}
		})
	}
}

func TestIsConfigValidation656(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{nil, false},
		{errors.New("config validation: workers must be >= 2 if set, got 1"), true},
		{fmt.Errorf("create engine: %w", errors.New("config validation: bad addr")), true},
		{errors.New("io_uring not available on this system"), false},
		{errors.New("cannot allocate memory"), false},
	} {
		if got := isConfigValidation(tc.err); got != tc.want {
			t.Errorf("isConfigValidation(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}
