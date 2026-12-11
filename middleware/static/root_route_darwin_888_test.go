//go:build darwin

package static

import "testing"

// macOS: the single-call lookup is O_NOFOLLOW_ANY.
func TestInRootLinkGoesThroughOSRootDarwin888(t *testing.T) { inRootLinkRoute888(t, true) }
