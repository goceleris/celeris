package rootfs

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The forms a lookup below a directory can take, side by side, at 1, 3 and 5
// elements below it (the file included). "by-name" is what was done before:
// it can be redirected by a symlink put in the path while it runs. "os.Root" is
// the standard library's lookup that cannot. "lookup" is Stat or Open: one call
// on Linux and macOS, os.Root elsewhere. "lookup-linked-base" is the same below
// a base that is a symlink (current -> release): the refused call, an open of the
// base, and the call beneath it. "lookup-in-root-link" is for a path whose first
// element is a symlink that stays inside, which ends in os.Root.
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
		linked, target := "l.js", "app.js"
		if depth > 1 {
			linked, target = "l/"+strings.TrimPrefix(name, "d/"), "d"
		}
		first, _, _ := strings.Cut(linked, "/")
		linkErr := os.Symlink(target, filepath.Join(dir, first))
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
		run("stat/lookup", func() error { _, err := Stat(dir, name, name); return err })
		run("stat/quick", func() error {
			_, ok, err := Quick(full, dir, name)
			if !ok {
				// no single-call form here: what a request then pays
				_, err = Stat(dir, name, name)
			}
			return err
		})
		// The 200: the open (and close).
		closing := func(f *os.File, err error) error {
			if err != nil {
				return err
			}
			return f.Close()
		}
		run("open/by-name", func() error { return closing(os.OpenFile(full, openFlags, 0)) })
		run("open/os.Root", func() error { return closing(rootOpen(dir, name)) })
		run("open/lookup", func() error { return closing(Open(dir, name, name)) })
		if baseErr == nil {
			run("stat/lookup-linked-base", func() error { _, err := Stat(current, name, name); return err })
			run("open/lookup-linked-base", func() error { return closing(Open(current, name, name)) })
		}
		if linkErr == nil {
			run("stat/lookup-in-root-link", func() error { _, err := Stat(dir, linked, name); return err })
			run("open/lookup-in-root-link", func() error { return closing(Open(dir, linked, name)) })
		}
	}
}
