//go:build linux

package adaptive

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// When RLIMIT_MEMLOCK funds fewer io_uring workers than the engines start, the
// adaptive engine starts on epoll and never switches to io_uring. The start-up
// line says so, with the limit it found and the value that would be enough.
func TestMemlockHeldIOUringOffIsLogged(t *testing.T) {
	prevL, prevB := memlockLimitBytes, memlockBytesFor
	memlockLimitBytes = func() (uint64, bool) { return 100 << 20, true } // 8 workers' worth
	memlockBytesFor = func(w int) uint64 { return uint64(w) * 12 << 20 }
	t.Cleanup(func() { memlockLimitBytes, memlockBytesFor = prevL, prevB })
	cfg := resource.Config{Resources: resource.Resources{Workers: 12}}

	logOf := func(t *testing.T) string {
		t.Helper()
		var buf bytes.Buffer
		logMemlockHeldIOUringOff(slog.New(slog.NewTextHandler(&buf, nil)), viableProfile(), cfg)
		return buf.String()
	}

	t.Run("ceiling below the worker count is named", func(t *testing.T) {
		t.Setenv("CELERIS_ADAPTIVE_START", "")
		withMemlock(t, 8)
		out := logOf(t)
		for _, w := range []string{"level=WARN", "io_uring is not used", "memlock_limit_bytes=104857600",
			"workers_funded=8", "workers_needed=12", "memlock_needed_bytes=150994944"} {
			if !strings.Contains(out, w) {
				t.Errorf("line lacks %q:\n%s", w, out)
			}
		}
		if n := strings.Count(out, "\n"); n != 1 {
			t.Errorf("%d lines, want one:\n%s", n, out)
		}
	})
	t.Run("ceiling at the worker count logs nothing", func(t *testing.T) {
		t.Setenv("CELERIS_ADAPTIVE_START", "")
		withMemlock(t, 12)
		if out := logOf(t); out != "" {
			t.Errorf("logged: %s", out)
		}
	})
	t.Run("no ceiling logs nothing", func(t *testing.T) {
		t.Setenv("CELERIS_ADAPTIVE_START", "")
		withMemlock(t, -1)
		if out := logOf(t); out != "" {
			t.Errorf("logged: %s", out)
		}
	})
	t.Run("an h2c server logs nothing", func(t *testing.T) {
		t.Setenv("CELERIS_ADAPTIVE_START", "")
		withMemlock(t, 8)
		h2c := resource.Config{Protocol: engine.H2C, Resources: resource.Resources{Workers: 12}}
		var buf bytes.Buffer
		logMemlockHeldIOUringOff(slog.New(slog.NewTextHandler(&buf, nil)), viableProfile(), h2c)
		if out := buf.String(); out != "" {
			t.Errorf("h2c logged: %s", out)
		}
	})
	t.Run("the operator chose the engine", func(t *testing.T) {
		withMemlock(t, 8)
		for _, v := range []string{"epoll", "iouring"} {
			t.Setenv("CELERIS_ADAPTIVE_START", v)
			if out := logOf(t); out != "" {
				t.Errorf("CELERIS_ADAPTIVE_START=%s logged: %s", v, out)
			}
		}
	})
}
