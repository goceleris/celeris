package celeris

import "fmt"

type nodeType uint8

const (
	static   nodeType = iota
	param             // :id
	catchAll          // *filepath
)

type node struct {
	path     string
	children []*node
	nType    nodeType
	handlers []HandlerFunc
	paramKey string
	fullPath string
	// async is the resolved per-route dispatch mode: true when the
	// handler chain for this route should run on the async dispatch
	// path (off the event-loop / worker thread). Resolved at
	// registration from the server default (Config.AsyncHandlers),
	// the owning group's override, and the route-level .Async()
	// override (most-specific wins). Read on the hot path via
	// search/find and the params-free routeAsync resolver.
	async bool
}

type segment struct {
	kind nodeType
	text string
}

// splitPath splits a path like "/users/:id/posts" into
// segments: ["users/", ":id", "posts"].
// The leading "/" is consumed by the root node.
func splitPath(path string) []segment {
	if path == "/" {
		return nil
	}
	// Skip leading /.
	path = path[1:]

	var segs []segment
	for len(path) > 0 {
		switch path[0] {
		case ':':
			end := findSegmentEnd(path)
			segs = append(segs, segment{kind: param, text: path[:end]})
			path = path[end:]
			// Skip following /.
			if len(path) > 0 && path[0] == '/' {
				segs = append(segs, segment{kind: static, text: "/"})
				path = path[1:]
			}
		case '*':
			segs = append(segs, segment{kind: catchAll, text: path})
			return segs
		default:
			// Static text until next special char or end.
			end := len(path)
			for i := range len(path) {
				if path[i] == ':' || path[i] == '*' {
					end = i
					break
				}
			}
			segs = append(segs, segment{kind: static, text: path[:end]})
			path = path[end:]
		}
	}
	return segs
}

// paramConflict returns the existing parameter node that a route made of segs
// would sit beside under another name, and the route's name for it: the first
// position where the route has a parameter, the tree already has one with a
// different name, and the segments before it are the same. It reads the tree
// and never changes it. A position where the route would split an existing
// static node is a new position, with no sibling to conflict with.
func paramConflict(root *node, segs []segment) (other *node, name string) {
	n := root
	for _, seg := range segs {
		switch seg.kind {
		case param:
			key := seg.text[1:]
			var same *node
			for _, ch := range n.children {
				if ch.nType != param {
					continue
				}
				if ch.paramKey != key {
					return ch, key
				}
				same = ch
			}
			if same == nil {
				return nil, ""
			}
			n = same
		case catchAll:
			return nil, ""
		default:
			if n = descendStatic(n, seg.text); n == nil {
				return nil, ""
			}
		}
	}
	return nil, ""
}

// descendStatic returns the node of n's static subtree that holds exactly text,
// or nil when text ends inside a node or leaves the tree.
func descendStatic(n *node, text string) *node {
	for _, ch := range n.children {
		if ch.nType != static {
			continue
		}
		cp := longestPrefix(text, ch.path)
		if cp == 0 {
			continue
		}
		if cp < len(ch.path) {
			return nil
		}
		if cp == len(text) {
			return ch
		}
		return descendStatic(ch, text[cp:])
	}
	return nil
}

// anyRoute returns the pattern of a route registered at or below n, to name the
// route that a conflicting registration is with.
func anyRoute(n *node) string {
	if n.fullPath != "" {
		return n.fullPath
	}
	for _, ch := range n.children {
		if p := anyRoute(ch); p != "" {
			return p
		}
	}
	return ""
}

func insertChild(parent *node, seg segment) *node {
	switch seg.kind {
	case param:
		key := seg.text[1:] // strip ':'
		for _, ch := range parent.children {
			if ch.nType == param && ch.paramKey == key {
				return ch
			}
		}
		child := &node{nType: param, paramKey: key}
		parent.children = insertSorted(parent.children, child)
		return child

	case catchAll:
		key := seg.text[1:] // strip '*'
		for _, ch := range parent.children {
			if ch.nType == catchAll {
				// A catch-all registered again takes the new name along with the
				// new handler (addRoute replaces that and logs the overwrite).
				ch.paramKey = key
				return ch
			}
		}
		child := &node{nType: catchAll, paramKey: key}
		parent.children = insertSorted(parent.children, child)
		return child

	default: // static
		return insertStatic(parent, seg.text)
	}
}

// insertSorted inserts a node into the children slice maintaining priority
// order: static < param < catchAll. This ensures static routes always take
// precedence over parametric routes regardless of registration order.
func insertSorted(children []*node, child *node) []*node {
	i := 0
	for i < len(children) && children[i].nType <= child.nType {
		i++
	}
	children = append(children, nil)
	copy(children[i+1:], children[i:])
	children[i] = child
	return children
}

func insertStatic(parent *node, text string) *node {
	for i, ch := range parent.children {
		if ch.nType != static {
			continue
		}

		cp := longestPrefix(text, ch.path)
		if cp == 0 {
			continue
		}

		// Full match with existing child.
		if cp == len(ch.path) && cp == len(text) {
			return ch
		}

		// The new text shares only the start of ch.path: split ch into
		// [prefix, suffix]. The suffix is ch itself, shortened, and the prefix
		// is a new node that takes its place in the parent. ch keeps every
		// field it had (handlers, fullPath, paramKey, async, children), so a
		// [Route] that holds it still holds the node that has its handlers,
		// and no field can be left behind by a copy.
		if cp < len(ch.path) {
			prefix := &node{path: ch.path[:cp], children: []*node{ch}}
			ch.path = ch.path[cp:]
			parent.children[i] = prefix
			ch = prefix
		}

		if cp == len(text) {
			return ch
		}

		// Remaining text to insert.
		return insertStatic(ch, text[cp:])
	}

	// No matching child at all.
	child := &node{path: text}
	parent.children = insertSorted(parent.children, child)
	return child
}

func search(n *node, path string, params *Params) ([]HandlerFunc, string, bool) {
	children := n.children
	// i is unsigned so that the compiler proves children[i] in range in the
	// second loop, which starts where this one stops.
	i := uint(0)
	// The static children come first (insertSorted), and no two of them start
	// with the same byte: insertStatic splits a node that shares a first byte
	// with new text (TestStaticSiblingsStartWithDistinctBytes). So the first
	// static child whose first byte is the path's is the only one that can take
	// the path, and the loop stops there; a child that does not start the path
	// costs one byte test and no call to the string compare. path[0] and
	// ch.path[0] are in range: find never gives search an empty path and a
	// recursive call gets a non-empty rest (TestSearchIsNeverGivenAnEmptyPath),
	// and a static node's path is never empty (TestStaticNodePathsAreNeverEmpty).
	for ; i < uint(len(children)); i++ {
		ch := children[i]
		if ch.nType != static {
			break
		}
		if path[0] != ch.path[0] {
			continue
		}
		// A one-byte prefix ("/" before a parameter) is matched by the byte
		// test alone.
		if len(path) > len(ch.path) && (len(ch.path) == 1 || path[:len(ch.path)] == ch.path) {
			if handlers, fp, as := search(ch, path[len(ch.path):], params); handlers != nil {
				return handlers, fp, as
			}
			// The loop goes on, although no later static sibling can match:
			// staying in the loop on this side, and leaving it on the
			// full-match side below, is what has the compiler lay out the
			// recursive call, not the full-match block, as the fall-through.
			continue
		}
		if len(path) == len(ch.path) && (len(path) == 1 || path == ch.path) {
			if ch.handlers != nil {
				return ch.handlers, ch.fullPath, ch.async
			}
			// The catch-all, if any, is the last child (insertSorted; a node has
			// at most one). A request that ends at the prefix gives "/", as the
			// catch-all below gives "/" and the rest.
			if k := len(ch.children); k > 0 {
				if gc := ch.children[k-1]; gc.nType == catchAll {
					*params = append(*params, Param{Key: gc.paramKey, Value: "/"})
					return gc.handlers, gc.fullPath, gc.async
				}
			}
			// This node takes the whole request but holds no route, as the
			// shared prefix of two longer static routes does ("se" of
			// "settings" and "search"). The parameter and the catch-all
			// siblings below still get their turn.
		}
		// No later static sibling starts with this byte.
		i++
		break
	}
	for ; i < uint(len(children)); i++ {
		ch := children[i]
		switch ch.nType {
		case param:
			end := findSegmentEnd(path)
			if end == 0 {
				continue
			}
			*params = append(*params, Param{Key: ch.paramKey, Value: path[:end]})
			remaining := path[end:]
			if remaining == "" {
				if ch.handlers != nil {
					return ch.handlers, ch.fullPath, ch.async
				}
				*params = (*params)[:len(*params)-1]
				continue
			}
			if handlers, fp, as := search(ch, remaining, params); handlers != nil {
				return handlers, fp, as
			}
			*params = (*params)[:len(*params)-1]

		case catchAll:
			*params = append(*params, Param{Key: ch.paramKey, Value: "/" + path})
			return ch.handlers, ch.fullPath, ch.async
		}
	}
	return nil, "", false
}

func longestPrefix(a, b string) int {
	maxLen := len(a)
	if len(b) < maxLen {
		maxLen = len(b)
	}
	for i := range maxLen {
		if a[i] != b[i] {
			return i
		}
	}
	return maxLen
}

func findSegmentEnd(path string) int {
	for i := range len(path) {
		if path[i] == '/' {
			return i
		}
	}
	return len(path)
}

// cleanPath collapses consecutive slashes: "//a///b" becomes "/a/b". It never
// removes a trailing slash, which the route lookup tells apart ("/a/" and "/a"
// are two paths, and "/a//" is "/a/").
func cleanPath(path string) string {
	if len(path) == 0 {
		return "/"
	}
	hasDouble := false
	for i := 1; i < len(path); i++ {
		if path[i] == '/' && path[i-1] == '/' {
			hasDouble = true
			break
		}
	}
	if !hasDouble {
		return path
	}
	buf := make([]byte, 0, len(path))
	buf = append(buf, path[0])
	for i := 1; i < len(path); i++ {
		if path[i] == '/' && path[i-1] == '/' {
			continue
		}
		buf = append(buf, path[i])
	}
	return string(buf)
}

// validatePath panics on a pattern that cannot be registered: a repeated slash
// (a request path is collapsed before the lookup, so no request could reach
// it), an empty parameter or catch-all name, a catch-all that is not a whole
// segment or not the last one. The messages that name the pattern say why.
func validatePath(path string) {
	for i := 1; i < len(path); i++ {
		if path[i] == '/' && path[i-1] == '/' {
			panic(fmt.Sprintf("celeris: route %q has a repeated slash: a request path is collapsed before the lookup, so no request reaches it; write the pattern with single slashes", path))
		}
	}
	for i := 0; i < len(path); i++ {
		switch path[i] {
		case ':':
			end := i + 1
			for end < len(path) && path[end] != '/' {
				end++
			}
			if end == i+1 {
				panic("path contains empty parameter name")
			}
		case '*':
			if path[i-1] != '/' {
				panic(fmt.Sprintf("celeris: route %q has a catch-all inside a segment: a catch-all is a whole last segment (/*name)", path))
			}
			if i+1 >= len(path) {
				panic("path contains empty catchAll name")
			}
			for j := i + 1; j < len(path); j++ {
				if path[j] == '/' {
					panic("catchAll parameter must be the last path segment")
				}
			}
			return
		}
	}
}
