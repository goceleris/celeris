package celeris

import (
	"fmt"
	"testing"
)

// walkNodes calls f for every node under n.
func walkNodes(n *node, f func(*node)) {
	f(n)
	for _, ch := range n.children {
		walkNodes(ch, f)
	}
}

// search compares the first byte of a static child's path with the first byte
// of the request path before it compares the whole prefix (path[0] ==
// ch.path[0]). That is in range only if a static node's path is never empty
// and search is never given an empty path. This test holds the first, in every
// registration order of a set of routes that share prefixes and split each
// other's nodes, and in the 200-route tree; TestSearchIsNeverGivenAnEmptyPath
// holds the second.
func TestStaticNodePathsAreNeverEmpty(t *testing.T) {
	check := func(name string, r *router) {
		t.Helper()
		for _, root := range r.trees {
			if root == nil {
				continue
			}
			walkNodes(root, func(n *node) {
				if n == root {
					return
				}
				if n.nType == static && n.path == "" {
					t.Errorf("%s: a static node has an empty path (fullPath %q)", name, n.fullPath)
				}
			})
		}
	}
	check("200-route tree", bench200Router(t))

	patterns := []string{"/a", "/ab", "/abc/:id", "/abd", "/a/:x", "/b/*rest", "/ab:y"}
	var perm func(k int, cur []string)
	count := 0
	perm = func(k int, cur []string) {
		if k == len(cur) {
			r := newRouter()
			for _, p := range cur {
				func() {
					defer func() { _ = recover() }() // a refused pattern registers nothing
					r.addRoute("GET", p, []HandlerFunc{noopHandler})
				}()
			}
			check("order "+cur[0]+" ...", r)
			count++
			return
		}
		for i := k; i < len(cur); i++ {
			cur[k], cur[i] = cur[i], cur[k]
			perm(k+1, cur)
			cur[k], cur[i] = cur[i], cur[k]
		}
	}
	perm(0, append([]string(nil), patterns...))
	if count != 5040 {
		t.Fatalf("checked %d registration orders, want 5040", count)
	}
}

// checkTreeShape fails t when a tree of r breaks what search relies on: in
// every node the static children come first, then the parameters, then the
// catch-all; no static child has an empty path; no two static children start
// with the same byte; and a node has at most one catch-all, as its last child.
// It walks every tree: the standard methods' and the custom methods'. Test
// files only: search pays nothing for it.
func checkTreeShape(t testing.TB, label string, r *router) {
	t.Helper()
	for i, root := range r.trees {
		if root != nil {
			checkNodeShape(t, fmt.Sprintf("%s: tree %d", label, i), root)
		}
	}
	for method, root := range r.customTrees {
		checkNodeShape(t, label+": tree "+method, root)
	}
}

func checkNodeShape(t testing.TB, label string, root *node) {
	t.Helper()
	walkNodes(root, func(n *node) {
		seen := map[byte]bool{}
		catchAlls := 0
		for i, ch := range n.children {
			if i > 0 && ch.nType < n.children[i-1].nType {
				t.Errorf("%s: children of %q out of order: %d after %d", label, n.path, ch.nType, n.children[i-1].nType)
			}
			if ch.nType == catchAll {
				catchAlls++
				if i != len(n.children)-1 {
					t.Errorf("%s: a catch-all under %q is not the last child", label, n.path)
				}
			}
			if ch.nType != static {
				continue
			}
			if ch.path == "" {
				t.Errorf("%s: a static child of %q has an empty path", label, n.path)
				continue
			}
			if seen[ch.path[0]] {
				t.Errorf("%s: two static children of %q start with %q", label, n.path, ch.path[0])
			}
			seen[ch.path[0]] = true
		}
		if catchAlls > 1 {
			t.Errorf("%s: %d catch-alls under %q", label, catchAlls, n.path)
		}
	})
}

// search stops at the first static child whose first byte is the path's, and
// looks for a catch-all only in the last child. That is right only if every
// tree has the shape checkTreeShape checks. This test checks it in every
// registration order of a set of routes that share prefixes and split each
// other's nodes, and in the 200-route tree; the router differentials check it
// on every tree they build.
func TestStaticSiblingsStartWithDistinctBytes(t *testing.T) {
	check := func(name string, r *router) {
		t.Helper()
		checkTreeShape(t, name, r)
	}
	check("200-route tree", bench200Router(t))

	patterns := []string{"/a", "/ab", "/abc/:id", "/abd", "/a/:x", "/b/*rest", "/ab:y", "/b/c"}
	var perm func(k int, cur []string)
	count := 0
	perm = func(k int, cur []string) {
		if k == len(cur) {
			r := newRouter()
			for _, p := range cur {
				func() {
					defer func() { _ = recover() }() // a refused pattern registers nothing
					r.addRoute("GET", p, []HandlerFunc{noopHandler})
				}()
			}
			check("order "+cur[0]+" ...", r)
			count++
			return
		}
		for i := k; i < len(cur); i++ {
			cur[k], cur[i] = cur[i], cur[k]
			perm(k+1, cur)
			cur[k], cur[i] = cur[i], cur[k]
		}
	}
	perm(0, append([]string(nil), patterns...))
	if count != 40320 {
		t.Fatalf("checked %d registration orders, want 40320", count)
	}
}

// find hands search a non-empty path: "" and "//" clean to "/", which is
// answered before search, one leading slash is dropped from a longer path, and
// search passes a non-empty remainder to its recursive calls. Every form of an
// odd path reaches no panic on trees with and without a "/" route.
func TestSearchIsNeverGivenAnEmptyPath(t *testing.T) {
	sets := [][]string{
		nil,
		{"/"},
		{"/*all"},
		{"/a", "/ab", "/:id"},
		{"/a/:x", "/b/*rest", "/ab:y"},
	}
	paths := []string{"", "/", "//", "///", "a", "/a", "a/", "/a/", "/a//", "//a", "x", "/x", "/x/", "/ab", "/ab/", "/b/", "/b", "\x00", "/\x00"}
	for _, set := range sets {
		r := routeSet(set...)
		for _, method := range []string{"GET", "POST", "PROPFIND"} {
			for _, p := range paths {
				var params Params
				r.find(method, p, &params)
			}
		}
	}
}
