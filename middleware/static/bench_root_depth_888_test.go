package static

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// BenchmarkStaticRootDepth888 is the cost read of celeris#888's lookup below
// the Root: the 304 and the 200 of a 4 KiB file 1, 3 and 5 elements below the
// Root (the file included), with a Root that is a plain directory and one that
// is a symlink to it (current -> release).
func BenchmarkStaticRootDepth888(b *testing.B) {
	for _, depth := range []int{1, 3, 5} {
		tmp, err := filepath.EvalSymlinks(b.TempDir())
		if err != nil {
			b.Fatal(err)
		}
		release := filepath.Join(tmp, "release")
		name := strings.Repeat("d/", depth-1) + "app.js"
		file := filepath.Join(release, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(file, make([]byte, 4096), 0o600); err != nil {
			b.Fatal(err)
		}
		mod := time.Unix(1_700_000_000, 0)
		if err := os.Chtimes(file, mod, mod); err != nil {
			b.Fatal(err)
		}
		roots := []struct{ kind, path string }{{"dir", release}}
		current := filepath.Join(tmp, "current")
		if err := os.Symlink("release", current); err == nil {
			roots = append(roots, struct{ kind, path string }{"symlink", current})
		}
		for _, r := range roots {
			mw := New(Config{Root: r.path, MaxAge: time.Hour})
			b.Run(fmt.Sprintf("304/depth%d/root-%s", depth, r.kind), func(b *testing.B) {
				benchPath888(b, mw, "/"+name, "if-none-match", weakETag(mod, 4096))
			})
			b.Run(fmt.Sprintf("200/depth%d/root-%s", depth, r.kind), func(b *testing.B) {
				benchPath888(b, mw, "/"+name)
			})
		}
	}
}
