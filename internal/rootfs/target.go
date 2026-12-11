package rootfs

import "strings"

// linkedPath reads what readlink(2) said of a descriptor's entry in /proc, into
// a buffer of size bytes. It is a path to judge a file by only when it is whole,
// absolute, and the name the file has now.
func linkedPath(link []byte, size int) (string, bool) {
	if len(link) == 0 || len(link) >= size || link[0] != '/' {
		return "", false
	}
	p := string(link)
	// The kernel adds this to the old name of a file that has been removed, or
	// replaced by another.
	if strings.HasSuffix(p, " (deleted)") {
		return "", false
	}
	return p, true
}

// allowed asks hidden about the part of target below the directory root names.
// Both are paths with no symlink. hidden judges a path element by element, so a
// target with no hidden element at all has none below root either, and root is
// asked for only when there is one somewhere.
func allowed(target string, root func() (string, bool), hidden func(rel string) bool) bool {
	if hidden == nil || !hidden(target[1:]) {
		return true
	}
	r, ok := root()
	if !ok {
		return false
	}
	rel, below := strings.CutPrefix(target, strings.TrimSuffix(r, "/")+"/")
	return below && !hidden(rel)
}
