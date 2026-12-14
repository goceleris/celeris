package rootfs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goceleris/celeris/internal/ctxkit"
)

// The forms a lookup below a directory can take, side by side, at 1, 3 and 5
// elements below it (the file included). "by-name" is what was done before:
// it can be redirected by a symlink put in the path while it runs. "os.Root" is
// the standard library's lookup that cannot. "lookup" is Stat or Open of a
// resolved name: one call on Linux and macOS, os.Root elsewhere.
//
// The rest are the lookups a request makes: Quick for a 304 and OpenFollow for
// a 200, then Stat or Open of the resolved name where those have no answer (the
// resolving itself is not in these rows). "linked-base" is below a base that is
// a symlink (current -> release); "relative-link" and "absolute-link" have a
// symlink that stays inside as their first element.
func BenchmarkForms(b *testing.B) {
	for _, depth := range []int{1, 3, 5} {
		dir, err := filepath.EvalSymlinks(b.TempDir())
		if err != nil {
			b.Fatal(err)
		}
		name := strings.Repeat("d/", depth-1) + "app.js"
		full := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			b.Fatal(err)
		}
		if err := os.WriteFile(full, make([]byte, 4096), 0o600); err != nil {
			b.Fatal(err)
		}
		first, rest, deep := strings.Cut(name, "/")
		through := func(link string) string {
			if deep {
				return link + "/" + rest
			}
			return link
		}
		relErr := os.Symlink(first, filepath.Join(dir, "rl"))
		absErr := os.Symlink(filepath.Join(dir, first), filepath.Join(dir, "al"))
		current := dir + "-current"
		baseErr := os.Symlink(dir, current)
		run := func(op string, fn func() error) {
			b.Run(fmt.Sprintf("%s/depth%d", op, depth), func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if err := fn(); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
		// The 304: a stat, then one lstat per element (main).
		run("stat/by-name-walk", func() error {
			if _, err := os.Stat(full); err != nil {
				return err
			}
			p := dir
			for _, el := range strings.Split(name, "/") {
				p += string(filepath.Separator) + el
				if _, err := os.Lstat(p); err != nil {
					return err
				}
			}
			return nil
		})
		run("stat/by-name-once", func() error { _, err := os.Stat(full); return err })
		run("stat/os.Root", func() error { _, err := rootStat(dir, name); return err })
		run("stat/lookup", func() error { _, err := Stat(dir, name); return err })
		// The 200: the open (and close).
		closing := func(f *os.File, err error) error {
			if err != nil {
				return err
			}
			return f.Close()
		}
		run("open/by-name", func() error { return closing(os.OpenFile(full, openFlags, 0)) })
		run("open/os.Root", func() error { return closing(rootOpen(dir, name)) })
		run("open/lookup", func() error { return closing(Open(dir, name)) })

		request := func(kind, base, asked string) {
			path := filepath.Join(base, filepath.FromSlash(asked))
			run("stat/"+kind, func() error {
				_, ok, err := Quick(path, base, asked, ctxkit.HiddenPath)
				if !ok {
					_, err = Stat(dir, name)
				}
				return err
			})
			run("open/"+kind, func() error {
				bb := Base{Dir: base}
				defer bb.Close()
				f, _, ok := bb.OpenFollow(asked, ctxkit.HiddenPath)
				if !ok {
					return closing(Open(dir, name))
				}
				return f.Close()
			})
		}
		request("plain", dir, name)
		if baseErr == nil {
			request("linked-base", current, name)
		}
		if relErr == nil {
			request("relative-link", dir, through("rl"))
		}
		if absErr == nil {
			request("absolute-link", dir, through("al"))
		}
	}
}
