//go:build !linux && !darwin

package static

import "testing"

// Windows and the others: every lookup is os.Root's.
func TestInRootLinkGoesThroughOSRootOther888(t *testing.T) { inRootLinkRoute888(t, false) }
