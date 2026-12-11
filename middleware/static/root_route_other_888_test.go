//go:build !linux && !darwin

package static

import "testing"

// Windows and the others: every lookup is os.Root's.
func TestInRootLinkRouteOther888(t *testing.T) {
	inRootLinkRoute888(t, false, func(link888, bool) route888 { return route888{osRoot: true} })
}
