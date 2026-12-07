package celeris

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

// searchAfterStatic finishes search's loop over children, the children of one
// node, after the static child taken took the whole of the path and holds no
// route: it tries their parameter and catch-all children for that path, which
// is taken.path byte for byte, in order, exactly as search's loop would go on
// from taken. It passes over the static children: none of them can match, since
// the static children of one node start with distinct bytes (insertStatic adds a
// static child only when no static sibling shares its first byte, and a split
// keeps the first byte) and the path starts with the first byte of taken. And
// none of the others comes before taken: insertSorted keeps every static child
// before every parameter and catch-all child.
//
// It is out of line, and search returns its result rather than continuing its
// loop, so that the compiler still predicts search's recursive call after a
// static match as the likely path and lays that call out as the fall-through,
// as before celeris#1529: a block that continues the loop there is predicted
// instead, and the call then sits behind a taken jump that every static match
// pays. It is declared before search to keep search's code where it was before
// celeris#1529 (amd64: at 0 mod 64); that holds only until code before it
// changes.
//
//go:noinline
func searchAfterStatic(taken *node, params *Params, children []*node) ([]HandlerFunc, string, bool) {
	path := taken.path
	for _, ch := range children {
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

func search(n *node, path string, params *Params) ([]HandlerFunc, string, bool) {
	children := n.children
	for _, ch := range children {
		switch ch.nType {
		case static:
			if len(path) >= len(ch.path) && path[:len(ch.path)] == ch.path {
				remaining := path[len(ch.path):]
				if remaining == "" {
					if ch.handlers != nil {
						return ch.handlers, ch.fullPath, ch.async
					}
					for _, gc := range ch.children {
						if gc.nType == catchAll {
							*params = append(*params, Param{Key: gc.paramKey, Value: ""})
							return gc.handlers, gc.fullPath, gc.async
						}
					}
					// This node takes the whole request but holds no route, as the
					// shared prefix of two longer static routes does ("se" of
					// "settings" and "search"). The parameter and catch-all
					// children still get their turn, in searchAfterStatic,
					// which takes all of children and passes over the static
					// ones.
					return searchAfterStatic(ch, params, children[:len(children):len(children)])
				}
				if handlers, fp, as := search(ch, remaining, params); handlers != nil {
					return handlers, fp, as
				}
			}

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

// cleanPath collapses consecutive slashes and ensures a leading slash.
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
	if len(buf) > 1 && buf[len(buf)-1] == '/' {
		buf = buf[:len(buf)-1]
	}
	return string(buf)
}

func validatePath(path string) {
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
