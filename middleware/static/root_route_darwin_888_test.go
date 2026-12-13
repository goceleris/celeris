//go:build darwin

package static

import "testing"

// macOS: a path with a link is resolved, and the result opened with
// O_NOFOLLOW_ANY; os.Root is not used. A 200 resolves its path whatever is in
// it, as before; a 304 for a path with no link below the Root does not.
func TestInRootLinkRouteDarwin888(t *testing.T) {
	inRootLinkRoute888(t, true, func(link link888, conditional bool) route888 {
		return route888{resolve: link != noLink888 || !conditional}
	})
}
