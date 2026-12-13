//go:build linux

package static

import "testing"

// Linux: the kernel follows a relative link beneath the Root (openat2,
// RESOLVE_BENEATH), so nothing is resolved in user space and os.Root is not
// used. It refuses every absolute link, so that one is resolved first.
func TestInRootLinkRouteLinux888(t *testing.T) {
	inRootLinkRoute888(t, true, func(link link888, _ bool) route888 {
		return route888{resolve: link == absoluteLink888}
	})
}
