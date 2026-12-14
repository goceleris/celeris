// Package rootfs looks a file up below a directory with a lookup that cannot
// leave that directory, whatever is renamed or linked while it runs
// (celeris#888).
//
// A check by name followed by a stat or an open by name leaves a window: a path
// element replaced by a symlink in between is followed. No lookup here makes a
// separate check. The lookup that finds the file is the one that keeps it inside
// the directory, and what is returned (the descriptor, or the size and mtime)
// belongs to the file that lookup reached.
//
// There are three lookups.
//
//   - The fast one is a single system call that refuses every symlink in the
//     path: openat2(2) with RESOLVE_NO_SYMLINKS on Linux, O_NOFOLLOW_ANY and
//     AT_SYMLINK_NOFOLLOW_ANY on macOS.
//   - On Linux, when the path does have a symlink, openat2 with RESOLVE_BENEATH
//     lets the kernel follow it and refuses, in the same step, one that leaves
//     the directory. It also refuses every absolute symlink, wherever it points.
//     /proc then says where the path ended, for what is decided by name. See
//     [Base.OpenFollow].
//   - Everything else is [os.Root]: whatever the fast call does not answer for
//     a path that has been resolved, a kernel without the calls, a filter that
//     refuses them. Windows and the other platforms have only os.Root.
//
// There is no fallback to an open or a stat by name.
//
// The directory itself is the caller's: symlinks in its own path are followed,
// so a directory that is a symlink a deploy repoints (current -> release-N)
// follows the deploy. When the fast call is refused for a symlink, it may be
// that one: the directory is opened by itself, its symlinks followed, and the
// lookups run beneath the handle. A [Base] holds that handle for one request and
// no longer.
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
// of the directory. The name it was given was resolved just before and found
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
// Dir is followed wherever its own symlinks lead. The first lookup that needs it
// opens it, once, and the later lookups of the Base go beneath that handle, so
// they see one directory even while Dir is repointed. The next request makes a
// new Base and follows Dir afresh. Nothing below the handle is looked up in a
// way that can leave it.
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
func Open(dir, name string) (*os.File, error) {
	b := Base{Dir: dir}
	defer b.Close()
	return b.Open(name)
}

// Stat is [Base.Stat] for a single lookup below dir.
func Stat(dir, name string) (Info, error) {
	b := Base{Dir: dir}
	defer b.Close()
	return b.Stat(name)
}

// Quick is [Base.Quick] for a single lookup below dir.
func Quick(full, dir, name string, hidden func(rel string) bool) (info Info, ok bool, err error) {
	b := Base{Dir: dir}
	defer b.Close()
	return b.Quick(full, name, hidden)
}

// Open opens a file below the base for reading, without leaving it. name is the
// resolved path of the file below the base, with no symlink in it: the caller
// resolved the path asked for and found it inside. "" is the base itself.
//
// The fast lookup, which follows no symlink, is given the name, and os.Root only
// what that refuses. The error wraps [ErrChanged] when what is in the path now
// leads out of the base.
func (b *Base) Open(name string) (*os.File, error) {
	name = orDot(name)
	if f, answered, err := fastOpen(b, name); answered {
		return f, err
	}
	return rootOpen(b.Dir, name)
}

// Stat is the Info of the file Open would reach, without opening it: a FIFO does
// not wait and a device's open is not called.
func (b *Base) Stat(name string) (Info, error) {
	name = orDot(name)
	if info, answered, err := fastStat(b, name); answered {
		return info, err
	}
	return rootStat(b.Dir, name)
}

// OpenFollow opens for reading the file that name leads to, name being a path
// below the base as a request gives it, symlinks and all. The kernel follows the
// symlinks that stay below the base and refuses one that leaves it as it goes,
// so nothing is resolved or checked beforehand.
//
// target is a path of the file with no symlink in it, for what is decided by its
// name (the content type): name itself when there was no symlink. hidden, if not
// nil, is asked about the part of target below the base.
//
// ok false is not a refusal of the request. It says that the file was not opened
// this way (no kernel that can, an absolute symlink, one that leaves the base, a
// hidden target, nothing there, no /proc to say where it led, any error), and
// the caller resolves the path and calls Open.
func (b *Base) OpenFollow(name string, hidden func(rel string) bool) (f *os.File, target string, ok bool) {
	if !Follows() || name == "" || name == "." {
		return nil, "", false
	}
	if f, answered, err := fastOpen(b, name); answered {
		if err != nil {
			return nil, "", false
		}
		if hidden != nil && hidden(name) {
			_ = f.Close()
			return nil, "", false
		}
		return f, name, true
	}
	return followOpen(b, name, hidden)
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

// Quick stats name, a slash path below the base with no "." or ".." element, as
// a request gives it, when that can be done without resolving it first. full is
// filepath.Join(b.Dir, name).
//
// ok true means that err, or info, is the answer: info is of a file the lookup
// reached without leaving the base, and, if it went through a symlink, one that
// hidden (asked about where it ended, when not nil) allows; err says there is no
// such file. ok false means that Quick has no answer (a symlink it cannot
// follow here, one that leaves the base or is absolute, a hidden target, an
// error) and the caller must resolve the path and call Stat.
func (b *Base) Quick(full, name string, hidden func(rel string) bool) (info Info, ok bool, err error) {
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
			info, ok = followStat(b, name, hidden)
			return info, ok, nil
		}
		return InfoOf(fi), true, nil
	}
	if info, answered, err := fastStat(b, name); answered {
		return info, true, err
	}
	info, ok = followStat(b, name, hidden)
	return info, ok, nil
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
