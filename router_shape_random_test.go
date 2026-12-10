package celeris

import (
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"
)

// TestRouterShapeRandom builds random routers from routes whose segments share
// first bytes ("s", "se", "search", "settings", "a", "ab", "abc" ...), with
// parameters, parameters inside a segment, catch-alls, trailing slashes, the
// root routes, patterns the router refuses, async routes and a custom method,
// registered in random order. What it pins is the tree invariants: every tree
// it builds must have the shape search relies on (checkTreeShape).
//
// Its answer check is a sanity check only, and it does not replace the router
// differentials, which compare the answers with a reference. It requires an
// answer to be a pattern registered for that method, with that pattern's
// parameter keys in order, non-empty parameter values and a catch-all value
// that starts with "/". It does not catch a lookup that wrongly finds no route
// (no fall-back after a failed static descent), a wrong parameter or catch-all
// value (one byte short passes), or the wrong one of several matching routes
// (an exact static route losing to a parameter sibling).
func TestRouterShapeRandom(t *testing.T) {
	n := 30000
	if testing.Short() {
		n = 3000
	}
	methods := []string{"GET", "GET", "GET", "POST", "PURGE"}
	lookups, found, refused, custom, backtracked := 0, 0, 0, 0, 0
	for seed := range n {
		rng := rand.New(rand.NewPCG(uint64(seed), 77))
		r := newRouter()
		var pats []string
		registered := map[string]map[string]bool{}
		for range 3 + rng.IntN(12) {
			p := shapePattern(rng)
			m := methods[rng.IntN(len(methods))]
			as := asyncDefault
			if rng.IntN(10) == 0 {
				as = asyncOn
			}
			if recoverMsg(func() { r.addRouteWithAsync(m, p, []HandlerFunc{noopHandler}, as) }) != "" {
				refused++
				continue
			}
			pats = append(pats, p)
			if registered[m] == nil {
				registered[m] = map[string]bool{}
			}
			registered[m][p] = true
		}
		label := "seed " + strconv.Itoa(seed)
		checkTreeShape(t, label, r)
		if len(r.customTrees) > 0 {
			custom++
		}
		for _, req := range shapeRequests(rng, pats) {
			for m := range registered {
				var params Params
				h, fp, _ := r.find(m, req, &params)
				lookups++
				if h == nil {
					if len(params) != 0 {
						t.Fatalf("%s: %s %q: no route, but params %v were left", label, m, req, params)
					}
					continue
				}
				found++
				if !registered[m][fp] {
					t.Fatalf("%s: %s %q reached %q, which is not a %s route; routes %q", label, m, req, fp, m, pats)
				}
				keys := shapeParamKeys(fp)
				if len(keys) != len(params) {
					t.Fatalf("%s: %s %q reached %q with params %v, want keys %v", label, m, req, fp, params, keys)
				}
				for i, k := range keys {
					if params[i].Key != k[1:] || params[i].Value == "" || k[0] == '*' && params[i].Value[0] != '/' {
						t.Fatalf("%s: %s %q reached %q with params %v, want keys %v", label, m, req, fp, params, keys)
					}
				}
				if shapeNeedsFallback(r, m, req, fp) {
					backtracked++
				}
			}
		}
	}
	t.Logf("seeds %d, lookups %d (found %d), refused registrations %d, routers with a custom-method tree %d, answers that needed a fall-back %d",
		n, lookups, found, refused, custom, backtracked)
	if refused == 0 || custom == 0 || backtracked == 0 || found == 0 {
		t.Fatal("the generator no longer reaches refused patterns, custom methods or fall-backs")
	}
}

var shapeAlpha = []string{"a", "b", "ab", "ba", "aa", "abc", "s", "se", "search", "settings", "x"}

func shapePattern(rng *rand.Rand) string {
	var b strings.Builder
	segs := 1 + rng.IntN(4)
	for i := range segs {
		b.WriteByte('/')
		switch k := rng.IntN(12); {
		case k < 6:
			b.WriteString(shapeAlpha[rng.IntN(len(shapeAlpha))])
		case k < 8:
			b.WriteString(":" + []string{"p", "q", "id"}[rng.IntN(3)])
		case k < 9:
			// A parameter inside a segment, after static text.
			b.WriteString(shapeAlpha[rng.IntN(len(shapeAlpha))] + ":" + []string{"p", "q"}[rng.IntN(2)])
		case k < 10:
			if i == segs-1 {
				b.WriteString("*" + []string{"rest", "all"}[rng.IntN(2)])
			} else {
				b.WriteString(shapeAlpha[rng.IntN(len(shapeAlpha))])
			}
		case k < 11:
			// Refused: a repeated slash, a catch-all inside a segment or not
			// last, empty names.
			b.WriteString([]string{"/a", "x*y", "*", ":", "*r/b"}[rng.IntN(5)])
		default:
			// An empty segment: a trailing slash, or "//", which is refused.
		}
	}
	p := b.String()
	if rng.IntN(5) == 0 {
		p += "/"
	}
	if rng.IntN(25) == 0 {
		p = []string{"/", "/*all", "/:id"}[rng.IntN(3)]
	}
	return p
}

// shapeRequests fills every pattern with values that start with a sibling's
// byte, adds "/", "x" and "/x" to each, takes every prefix of each, and adds
// random paths and odd forms.
func shapeRequests(rng *rand.Rand, pats []string) []string {
	var out []string
	vals := []string{"a", "b", "s", "se", "x", "ab", "abc", "zz", "settings", "search", "1"}
	fill := func(p string) string {
		var b strings.Builder
		for i := 0; i < len(p); i++ {
			switch p[i] {
			case ':':
				j := i
				for j < len(p) && p[j] != '/' {
					j++
				}
				b.WriteString(vals[rng.IntN(len(vals))])
				i = j - 1
			case '*':
				b.WriteString(vals[rng.IntN(len(vals))])
				if rng.IntN(2) == 0 {
					b.WriteString("/" + vals[rng.IntN(len(vals))])
				}
				i = len(p)
			default:
				b.WriteByte(p[i])
			}
		}
		return b.String()
	}
	for _, p := range pats {
		f := fill(p)
		out = append(out, f, f+"/", f+"x", f+"/x")
		for k := 1; k < len(f); k++ {
			out = append(out, f[:k])
		}
	}
	for range 40 {
		var b strings.Builder
		for range 1 + rng.IntN(4) {
			b.WriteString("/" + vals[rng.IntN(len(vals))])
		}
		out = append(out, b.String())
	}
	return append(out, "/", "", "*", "abc", "//", "/a//b")
}

// shapeParamKeys returns the parameters of a pattern in order, each with its
// sigil: ":id" or "*rest".
func shapeParamKeys(pattern string) []string {
	var keys []string
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case ':':
			j := i + 1
			for j < len(pattern) && pattern[j] != '/' {
				j++
			}
			keys = append(keys, pattern[i:j])
			i = j - 1
		case '*':
			return append(keys, pattern[i:])
		}
	}
	return keys
}

// shapeNeedsFallback reports whether the answer needed a fall-back: a lookup
// that commits to the static child starting the path, and never falls back to
// a parameter or catch-all sibling after it, answers differently. It measures
// the generator only.
func shapeNeedsFallback(r *router, method, req, fp string) bool {
	path := cleanPath(req)
	if path == "/" {
		return false
	}
	if path[0] == '/' {
		path = path[1:]
	}
	var root *node
	if i := methodIndex(method); i >= 0 {
		root = r.trees[i]
	} else {
		root = r.customTrees[method]
	}
	if root == nil {
		return false
	}
	return shapeNoFallback(root, path) != fp
}

func shapeNoFallback(n *node, path string) string {
	for _, ch := range n.children {
		if ch.nType == static && ch.path[0] == path[0] {
			if len(path) > len(ch.path) && path[:len(ch.path)] == ch.path {
				return shapeNoFallback(ch, path[len(ch.path):])
			}
			if path == ch.path && ch.handlers != nil {
				return ch.fullPath
			}
			if path == ch.path && len(ch.children) > 0 && ch.children[len(ch.children)-1].nType == catchAll {
				return ch.children[len(ch.children)-1].fullPath
			}
			return ""
		}
	}
	for _, ch := range n.children {
		switch ch.nType {
		case param:
			end := findSegmentEnd(path)
			if end == 0 {
				continue
			}
			if path[end:] == "" {
				if ch.handlers != nil {
					return ch.fullPath
				}
				continue
			}
			if fp := shapeNoFallback(ch, path[end:]); fp != "" {
				return fp
			}
		case catchAll:
			return ch.fullPath
		}
	}
	return ""
}
