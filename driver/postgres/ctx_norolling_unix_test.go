//go:build unix

package postgres

import "testing"

// The same as TestANeverEndingContextDoesNotWaitForeverForAReset1673 in the mode
// without the rolling deadline, on the platforms where the default is the other one
// (on Windows the default is this mode, and the test above is the same test).
func TestANeverEndingContextDoesNotWaitForeverForAResetWithoutTheRollingDeadline(t *testing.T) {
	withRolling(t, false)
	neverEndingContextGetsTheReset(t)
}
