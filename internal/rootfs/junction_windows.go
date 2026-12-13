//go:build windows

package rootfs

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// openFlags is how a file is opened for serving.
const openFlags = os.O_RDONLY

// maxJunctions bounds the junctions followed in one name.
const maxJunctions = 8

// followJunctions rewrites name, a path below dir, so that it goes through no
// directory junction. A junction's target is always an absolute path, which
// os.Root refuses wherever it points; one that points inside dir has served
// files so far and keeps doing so. The result is only a name: it is opened
// through os.Root like any other, which refuses it if the tree changed.
func followJunctions(dir, name string) (string, bool) {
	root, err := os.Stat(dir)
	if err != nil {
		return "", false
	}
	rest := strings.Split(filepath.FromSlash(name), `\`)
	done, followed := "", 0
	for len(rest) > 0 {
		next := filepath.Join(done, rest[0])
		rest = rest[1:]
		full := filepath.Join(dir, next)
		fi, err := os.Lstat(full)
		if err != nil {
			return "", false
		}
		if fi.Mode()&fs.ModeIrregular == 0 {
			done = next
			continue
		}
		target, err := os.Readlink(full)
		if err != nil || !filepath.IsAbs(target) || followed == maxJunctions {
			return "", false
		}
		followed++
		below, ok := relByIdentity(root, filepath.Clean(target))
		if !ok {
			return "", false
		}
		if below != "" {
			rest = append(strings.Split(below, `\`), rest...)
		}
		done = ""
	}
	if followed == 0 {
		return "", false
	}
	if done == "" {
		done = "."
	}
	return done, true
}

// relByIdentity is target relative to the directory root describes, found by
// climbing target until a parent is that very directory: the two paths may spell
// it differently (case, short names).
func relByIdentity(root fs.FileInfo, target string) (string, bool) {
	below := ""
	for p := target; ; {
		if fi, err := os.Stat(p); err == nil && os.SameFile(fi, root) {
			return below, true
		}
		parent := filepath.Dir(p)
		if parent == p {
			return "", false
		}
		below = filepath.Join(filepath.Base(p), below)
		p = parent
	}
}
