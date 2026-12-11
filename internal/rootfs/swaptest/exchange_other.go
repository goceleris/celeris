//go:build !linux && !darwin

package swaptest

import "errors"

// Exchange swaps the two names in one step.
func Exchange(_, _ string) error { return errors.New("not supported on this platform") }
