package rootfs

import (
	"strings"

	"github.com/goceleris/celeris/internal/ctxkit"
)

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
// Both are paths with no symlink. A hidden rule hides at most what
// ctxkit.HiddenPath does (the static middleware's excepts its Index name), so a
// target with no hidden element at all is allowed without asking for root. The
// rule itself is only ever asked about the part below root: on a whole path an
// exception could match elements that belong to root's own name.
func allowed(target string, root func() (string, bool), hidden func(rel string) bool) bool {
	if hidden == nil || !ctxkit.HiddenPath(target[1:]) {
		return true
	}
	r, ok := root()
	if !ok {
		return false
	}
	rel, below := strings.CutPrefix(target, strings.TrimSuffix(r, "/")+"/")
	return below && !hidden(rel)
}
