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
// Root (the file included):
//
//   - root-dir: no symlink anywhere, the single-call lookup;
//   - root-symlink: the Root is a symlink (current -> release), looked up
//     beneath a handle of it;
//   - in-root-link-relative and -absolute: the first element of the path is a
//     symlink that stays inside the Root (at depth 1 it is the file), which
//     goes through os.Root.
//
// Only the
// public API and helpers older than this change are used, so the same file
// runs against the code before it.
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
		type row struct{ kind, root, path string }
		rows := []row{{"root-dir", release, name}}
		current := filepath.Join(tmp, "current")
		if err := os.Symlink("release", current); err == nil {
			rows = append(rows, row{"root-symlink", current, name})
		}
		// the element the links stand for, and the names that go through them
		first, rest, deep := strings.Cut(name, "/")
		for _, l := range []struct{ kind, link, target string }{
			{"in-root-link-relative", "rl", first},
			{"in-root-link-absolute", "al", filepath.Join(release, first)},
		} {
			if err := os.Symlink(l.target, filepath.Join(release, l.link)); err != nil {
				continue
			}
			p := l.link
			if deep {
				p += "/" + rest
			}
			rows = append(rows, row{l.kind, release, p})
		}
		for _, r := range rows {
			mw := New(Config{Root: r.root, MaxAge: time.Hour})
			b.Run(fmt.Sprintf("304/depth%d/%s", depth, r.kind), func(b *testing.B) {
				benchPath888(b, mw, "/"+r.path, "if-none-match", weakETag(mod, 4096))
			})
			b.Run(fmt.Sprintf("200/depth%d/%s", depth, r.kind), func(b *testing.B) {
				benchPath888(b, mw, "/"+r.path)
			})
		}
	}
}
