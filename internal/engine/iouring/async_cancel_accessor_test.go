//go:build linux

package iouring

import (
	"io"
	"log/slog"
	"testing"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// Engine.AsyncCancelFlags is the answer the adaptive engine reads before it
// recommends or commits the switch back to epoll (item 98): a connection held
// on an io_uring engine whose reap is off cannot be handed back, so the switch
// back must not run on one. The accessor returns what New stored from the
// probe, and nothing else.

// TestAsyncCancelFlagsAccessorReturnsTheStoredAnswer: no ring, no kernel.
func TestAsyncCancelFlagsAccessorReturnsTheStoredAnswer(t *testing.T) {
	for _, tc := range []struct {
		flags bool
		want  bool
	}{{true, true}, {false, false}} {
		e := &Engine{asyncCancelFlags: tc.flags}
		if got := e.AsyncCancelFlags(); got != tc.want {
			t.Errorf("asyncCancelFlags=%v: AsyncCancelFlags() = %v, want %v", tc.flags, got, tc.want)
		}
	}
	// The zero value is the safe one: an engine nobody set reads as "no
	// answer", the reading that blocks the switch back.
	if (&Engine{}).AsyncCancelFlags() {
		t.Error("the zero Engine reports async-cancel flags: an unset answer must read as none")
	}
}

// TestAsyncCancelFlagsAccessorFollowsTheProbeAnswer: through New, for each
// answer the probe can give. Accepted gives an engine that reports true. No
// answer and an unrecognised answer give an engine (from 5.19) that reports
// false, which is the case the adaptive engine blocks the switch back for. A
// rejection gives no engine at all (New refuses io_uring, celeris#682), so
// there is nothing for the accessor to be asked on. Skips, and fails under the
// require variable, where no io_uring engine can be built.
func TestAsyncCancelFlagsAccessorFollowsTheProbeAnswer(t *testing.T) {
	saved := runAsyncCancelProbe
	var give asyncCancelProbe
	runAsyncCancelProbe = func() (asyncCancelProbe, string) {
		return give, "item98 injected: " + give.String()
	}
	t.Cleanup(func() {
		runAsyncCancelProbe = saved
		resetAsyncCancelProbeCache() // the next New probes the kernel again
	})
	cfg := resource.Config{
		Addr:     "127.0.0.1:0",
		Protocol: engine.HTTP1,
		Logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	// An engine must be buildable at all here: the accepted answer is the one
	// every kernel from 5.19 can be forced to.
	resetAsyncCancelProbeCache()
	give = asyncCancelAccepted
	base, err := New(cfg, transplantTestHandler{})
	if err != nil {
		skipOrFail656(t, "iouring engine unavailable: %v", err)
	}
	if !base.AsyncCancelFlags() {
		t.Fatal("answer accepted: AsyncCancelFlags() = false, want true")
	}
	fromFloor := base.profile.KernelMajor > 5 || (base.profile.KernelMajor == 5 && base.profile.KernelMinor >= 19)

	for _, tc := range []struct {
		answer    asyncCancelProbe
		wantNoNew bool // New refuses: no engine
		want      bool
	}{
		{asyncCancelNoAnswer, false, false},
		{asyncCancelUnexpected, false, false},
		{asyncCancelRejected, true, false},
	} {
		resetAsyncCancelProbeCache()
		give = tc.answer
		e, err := New(cfg, transplantTestHandler{})
		switch {
		case tc.wantNoNew:
			if err == nil {
				t.Errorf("answer %v: New built an engine, want a refusal", tc.answer)
			}
		case !fromFloor:
			// Before 5.19 New refuses on the version, whatever the probe said.
			if err == nil {
				t.Errorf("answer %v on kernel %s: New built an engine before 5.19", tc.answer, base.profile.KernelVersion)
			}
		case err != nil:
			t.Errorf("answer %v: New: %v, want an engine with the reap off", tc.answer, err)
		default:
			if got := e.AsyncCancelFlags(); got != tc.want {
				t.Errorf("answer %v: AsyncCancelFlags() = %v, want %v", tc.answer, got, tc.want)
			}
		}
	}
}
