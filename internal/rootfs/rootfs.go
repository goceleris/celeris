// Package rootfs looks a file up below a directory with a lookup that cannot
// leave that directory, whatever is renamed or linked while it runs
// (celeris#888).
//
// A check by name followed by a stat or an open by name leaves a window: a path
// element replaced by a symlink in between is followed. Open and Stat make no
// separate check. The lookup that finds the file is the one that keeps it inside
// the directory, and what is returned (the descriptor, or the size and mtime)
// belongs to the file that lookup reached.
//
// The directory itself is the caller's: symlinks in its own path are followed,
// on every call, so a directory that is a symlink a deploy repoints
// (current -> release-N) follows the deploy.
//
// On Linux the lookup is openat2(2) with RESOLVE_NO_SYMLINKS: one system call,
// whatever the depth. Everywhere else, and on a Linux where openat2 is not
// available (before 5.6, or refused by a seccomp filter), it is [os.Root],
// opened for the call.
package rootfs

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// ErrChanged is wrapped by the error of a lookup that met a symlink it does not
// follow: one that leads out of the directory, or, on Linux, any symlink. The
// names Open and Stat are given were resolved just before and hold no symlink,
// so it means the tree changed under the request.
var ErrChanged = errors.New("celeris: a symlink appeared in the path")

// Info is what a response needs to know about a file.
type Info struct {
	Mode    fs.FileMode
	Size    int64
	ModTime time.Time
}

// IsDir reports whether the file is a directory.
func (i Info) IsDir() bool { return i.Mode.IsDir() }

// InfoOf is the Info of fi.
func InfoOf(fi fs.FileInfo) Info {
	return Info{Mode: fi.Mode(), Size: fi.Size(), ModTime: fi.ModTime()}
}

// Quick stats name, a slash path below dir with no "." or ".." element, when it
// can do so in one lookup that follows no symlink below dir. full is
// filepath.Join(dir, name).
//
// ok true means that err, or info, is the answer: info is of a file reached
// without a symlink, so it is inside dir and is the file name says; err says
// there is no such file. ok false means that Quick has no answer (a symlink on
// the way, an unexpected error, a platform with no single-call form for a name
// of more than one element) and the caller must resolve the path itself.
func Quick(full, dir, name string) (info Info, ok bool, err error) {
	if name == "" || name == "." {
		return Info{}, false, nil
	}
	if !strings.ContainsRune(filepath.FromSlash(name), filepath.Separator) {
		// One element: there is no parent below dir that could be replaced, and
		// lstat does not follow the element itself.
		fi, err := os.Lstat(full)
		if err != nil {
			if isMissing(err) {
				return Info{}, true, err
			}
			return Info{}, false, nil
		}
		if fi.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 {
			return Info{}, false, nil
		}
		return InfoOf(fi), true, nil
	}
	return quickDeep(full, dir, name)
}

func isMissing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

// rootStat is Stat through os.Root.
func rootStat(dir, name string) (Info, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return Info{}, err
	}
	defer func() { _ = r.Close() }()
	fi, err := r.Stat(name)
	if err != nil {
		if n, ok := followJunctions(dir, name); ok {
			fi, err = r.Stat(n)
		}
	}
	if err != nil {
		if refused(r, err) {
			return Info{}, changed("stat", dir, name)
		}
		return Info{}, err
	}
	return InfoOf(fi), nil
}

// rootOpen is Open through os.Root.
func rootOpen(dir, name string) (*os.File, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return openDenied(dir, name, err)
	}
	defer func() { _ = r.Close() }()
	f, err := r.OpenFile(name, openFlags, 0)
	if err != nil {
		if n, ok := followJunctions(dir, name); ok {
			f, err = r.OpenFile(n, openFlags, 0)
		}
	}
	if err != nil {
		if refused(r, err) {
			return nil, changed("open", dir, name)
		}
		return openDenied(dir, name, err)
	}
	return f, nil
}

// refused reports whether err is os.Root saying that the name leads out of the
// root. The package does not export that error, so it is asked for one: ".."
// leads out of every root.
func refused(r *os.Root, err error) bool {
	if errors.Is(err, syscall.ELOOP) {
		return true
	}
	_, probe := r.Lstat("..")
	var pe *fs.PathError
	return errors.As(probe, &pe) && errors.Is(err, pe.Err)
}

func changed(op, dir, name string) error {
	return &fs.PathError{Op: op, Path: filepath.Join(dir, name), Err: ErrChanged}
}
