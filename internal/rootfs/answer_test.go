//go:build linux || darwin

package rootfs

import (
	"os"
	"testing"
)

// mustAnswer turns fastOpen's three results into the two of an open, failing the
// test when there was no answer.
func mustAnswer(t *testing.T) func(*os.File, bool, error) (*os.File, error) {
	return func(f *os.File, answered bool, err error) (*os.File, error) {
		t.Helper()
		if !answered {
			t.Fatal("the single-call lookup did not answer")
		}
		return f, err
	}
}
