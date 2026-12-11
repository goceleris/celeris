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
// There are two lookups. The fast one is a single system call that refuses every
// symlink in the path: openat2(2) with RESOLVE_NO_SYMLINKS on Linux,
// O_NOFOLLOW_ANY and AT_SYMLINK_NOFOLLOW_ANY on macOS. Whatever it does not
// answer, with the file or with "no such file", goes to [os.Root], opened for
// the call: a symlink below the directory, a kernel without the call, a filter
// or a filesystem that refuses it, any other error. Windows and the other
// platforms have only os.Root. There is no fallback to an open or a stat by
// name.
//
// The directory itself is the caller's: symlinks in its own path are followed,
// so a directory that is a symlink a deploy repoints (current -> release-N)
// follows the deploy. When the fast call is refused for a symlink, it may be
// that one: the directory is opened by itself, its symlinks followed, and the
// same call runs beneath the handle, where it still refuses every symlink. A
// [Base] holds that handle for one request and no longer.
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

// ErrChanged is wrapped by the error of a lookup that met a symlink leading out
// of the directory. The name os.Root is given was resolved just before and found
// inside, so it means the tree changed under the request.
var ErrChanged = errors.New("celeris: a symlink in the path leads out of the directory")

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

// Base is a base directory for the lookups of one request.
//
// Dir is followed wherever its own symlinks lead. The first lookup that finds a
// symlink there opens it, once, and the later lookups of the Base go beneath
// that handle, so they see one directory even while Dir is repointed. The next
// request makes a new Base and follows Dir afresh. Everything below the handle
// is looked up without following a symlink, or through os.Root.
//
// The zero value with Dir set is ready to use. Close releases the handle. A
// Base is not for concurrent use.
type Base struct {
	Dir    string
	handle int // the descriptor of Dir plus one; 0 while it is not open
}

// Close releases the handle, if one was opened.
func (b *Base) Close() {
	if b.handle != 0 {
		closeHandle(b.handle - 1)
		b.handle = 0
	}
}

// Open is [Base.Open] for a single lookup below dir.
func Open(dir, requested, resolved string) (*os.File, error) {
	b := Base{Dir: dir}
	defer b.Close()
	return b.Open(requested, resolved)
}

// Stat is [Base.Stat] for a single lookup below dir.
func Stat(dir, requested, resolved string) (Info, error) {
	b := Base{Dir: dir}
	defer b.Close()
	return b.Stat(requested, resolved)
}

// Quick is [Base.Quick] for a single lookup below dir.
func Quick(full, dir, name string) (info Info, ok bool, err error) {
	b := Base{Dir: dir}
	defer b.Close()
	return b.Quick(full, name)
}

// Open opens a file below the base for reading, without leaving it.
//
// requested is the path below the base as the request names it, symlinks and
// all, and resolved is where that led when the caller resolved it: a path below
// the base with no symlink in it. The fast lookup is given requested, so it
// answers only for a path without a symlink below the base. Otherwise os.Root is
// given resolved: it refuses an absolute symlink wherever it points, and
// resolved has none, so a path through an absolute symlink that stays inside is
// served. Pass the same name twice when there is only one. "" is the base
// itself.
//
// The error wraps [ErrChanged] when what is in the path now leads out of the
// base.
func (b *Base) Open(requested, resolved string) (*os.File, error) {
	requested, resolved = orDot(requested), orDot(resolved)
	if f, answered, err := fastOpen(b, requested); answered {
		return f, err
	}
	f, err := rootOpen(b.Dir, resolved)
	if errors.Is(err, fs.ErrPermission) && resolved != requested {
		// os.Root opens every directory on the way for reading. The fast
		// lookup needs only the permission to search them, and resolved holds
		// no symlink for it to refuse.
		if f, answered, ferr := fastOpen(b, resolved); answered && ferr == nil {
			return f, nil
		}
	}
	return f, err
}

// Stat is the Info of the file Open would reach, without opening it: a FIFO does
// not wait and a device's open is not called.
func (b *Base) Stat(requested, resolved string) (Info, error) {
	requested, resolved = orDot(requested), orDot(resolved)
	if info, answered, err := fastStat(b, requested); answered {
		return info, err
	}
	info, err := rootStat(b.Dir, resolved)
	if errors.Is(err, fs.ErrPermission) && resolved != requested {
		if info, answered, ferr := fastStat(b, resolved); answered && ferr == nil {
			return info, nil
		}
	}
	return info, err
}

// Split is a dir and a name to give Open or Stat for a path that is itself the
// base of a request, such as a base directory that is a file.
func Split(path string) (dir, name string) {
	dir = filepath.Dir(path)
	if dir == path {
		return path, "."
	}
	return dir, filepath.Base(path)
}

func orDot(name string) string {
	if name == "" {
		return "."
	}
	return name
}

// Quick stats name, a slash path below the base with no "." or ".." element,
// when the fast lookup alone can do it. full is filepath.Join(b.Dir, name).
//
// ok true means that err, or info, is the answer: info is of a file reached
// without a symlink below the base, so it is inside it and is the file name
// says; err says there is no such file. ok false means that Quick has no answer
// (a symlink on the way, an error, a platform with no single-call form for a
// name of more than one element) and the caller must resolve the path and call
// Stat.
func (b *Base) Quick(full, name string) (info Info, ok bool, err error) {
	if name == "" || name == "." {
		return Info{}, false, nil
	}
	if !strings.ContainsRune(filepath.FromSlash(name), filepath.Separator) {
		// One element: there is no parent below the base that could be
		// replaced, and lstat does not follow the element itself.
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
	return fastStat(b, name)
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
		return nil, err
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
		return nil, err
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
