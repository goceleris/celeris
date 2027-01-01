//go:build linux

package adaptive

import "time"

// Seams for the external test package adaptive_test (switchback_cycle_98_linux_test.go),
// which has to import the root package and its middleware and so cannot be
// part of package adaptive. This file is compiled only into the test binary.

// SkipOrFailUpswitch662 is the package's one skip gate for tests that need
// io_uring (skip, or fail under CELERIS_REQUIRE_UPSWITCH=1).
var SkipOrFailUpswitch662 = skipOrFailUpswitch662

// SetIdleForTest sets the idle window of the switch back and its two floors
// (requests and payload bytes a second on average), under switchMu. The tests
// that judge what a switch back does to a connection, not when it fires, make
// the window trivially met with it (a short window, floors no test load reaches);
// the tests that judge the rule set the production floors and a short window.
func (e *Engine) SetIdleForTest(window time.Duration, maxReqPerSec, maxBytesPerSec float64) {
	e.switchMu.Lock()
	e.ctrl.idleWindow = window
	e.ctrl.idleMaxRequestsPerSec = maxReqPerSec
	e.ctrl.idleMaxBytesPerSec = maxBytesPerSec
	e.ctrl.state.idleOK = false
	e.switchMu.Unlock()
}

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
