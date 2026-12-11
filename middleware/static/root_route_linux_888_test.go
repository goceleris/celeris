//go:build linux

package static

import "testing"

// Linux: the single-call lookup is openat2.
func TestInRootLinkGoesThroughOSRootLinux888(t *testing.T) { inRootLinkRoute888(t, true) }
