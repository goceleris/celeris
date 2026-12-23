//go:build linux

package adaptive

import "time"

// Seams for the external test package adaptive_test (switchback_cycle_98_linux_test.go),
// which has to import the root package and its middleware and so cannot be
// part of package adaptive. This file is compiled only into the test binary.

// SkipOrFailUpswitch662 is the package's one skip gate for tests that need
// io_uring (skip, or fail under CELERIS_REQUIRE_UPSWITCH=1).
var SkipOrFailUpswitch662 = skipOrFailUpswitch662

// TuneControllerForTest sets the post-switch cooldown, and clears the
// oscillation lock, the switch history and the tick counts, under switchMu, so
// that a test can drive the controller through many switches (the 3-switches-
// in-5-minutes lock is the production throttle, not what such a test judges).
func (e *Engine) TuneControllerForTest(cooldown time.Duration) {
	e.switchMu.Lock()
	e.ctrl.cooldown = cooldown
	e.switchMu.Unlock()
	resetSwitchState(e)
}
