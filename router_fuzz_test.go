package celeris

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

func FuzzCleanPath(f *testing.F) {
	f.Add("/")
	f.Add("/a")
	f.Add("//a")
	f.Add("///a///b///")
	f.Add("//")
	f.Add("/a/b/c")
	f.Add("/a//b")
	f.Fuzz(func(t *testing.T, path string) {
		// cleanPath is only called on paths from HTTP requests, which
		// always start with '/'. Prefix to ensure valid input.
		if len(path) == 0 || path[0] != '/' {
			path = "/" + path
		}
		result := cleanPath(path)
		if len(result) == 0 || result[0] != '/' {
			t.Errorf("cleanPath(%q) = %q, must start with /", path, result)
		}
		if len(result) > 1 && strings.Contains(result, "//") {
			t.Errorf("cleanPath(%q) = %q, contains //", path, result)
		}
	})
}

func FuzzRouterFind(f *testing.F) {
	f.Add("/")
	f.Add("/users/42")
	f.Add("/files/css/style.css")
	f.Add("/api/v1/items")
	f.Add("")
	f.Add("//")
	f.Add("/a/b/c/d/e/f")
	f.Add("/users/")
	f.Add("/%00/null")
	f.Fuzz(func(_ *testing.T, path string) {
		r := newRouter()
		noop := []HandlerFunc{func(_ *Context) error { return nil }}
		r.addRoute("GET", "/", noop)
		r.addRoute("GET", "/users/:id", noop)
		r.addRoute("GET", "/files/*filepath", noop)
		r.addRoute("GET", "/api/v1/items", noop)
		var params Params
		r.find("GET", path, &params) // must not panic
	})
}

// The differential test compares the radix tree with a naive matcher over
// random route sets and random requests. The reference reads the patterns as
// text and never builds a tree: a pattern matches a request when its literal
// bytes equal the request's, each :name takes the whole next segment (at least
// one byte) and a *name takes the rest; of the patterns that match, the one
// that has a literal byte where the other has a parameter, and a parameter
// where the other has a catch-all, wins at their first difference (a pattern
// that ends there beats one that goes on). That is the precedence the router
// documents, whatever the order the routes were registered in.

var diffLiterals = []string{"s", "se", "sea", "set", "search", "settings", "a", "ab", "abc", "users", "files"}

var diffValues = []string{"se", "s", "42", "settings", "x", "a", "sea", "searc"}

// diffRoute is one registered route of a random set.
type diffRoute struct {
	method  string
	pattern string
	async   bool
}

// diffPattern builds a random pattern from literal segments, parameters named
// by their position (so siblings never differ only by name), and sometimes a
// trailing catch-all or trailing slash.
func diffPattern(rng *rand.Rand) string {
	depth := rng.IntN(4)
	var b strings.Builder
	for i := range depth {
		b.WriteByte('/')
		if rng.IntN(3) == 0 {
			fmt.Fprintf(&b, ":p%d", i)
		} else {
			b.WriteString(diffLiterals[rng.IntN(len(diffLiterals))])
		}
	}
	switch rng.IntN(6) {
	case 0:
		b.WriteString("/*c")
	case 1:
		b.WriteByte('/')
	}
	if b.Len() == 0 {
		return "/"
	}
	return b.String()
}

func diffRouteSet(rng *rand.Rand) []diffRoute {
	seen := map[string]bool{}
	var routes []diffRoute
	for range 4 + rng.IntN(10) {
		method := "GET"
		switch rng.IntN(10) {
		case 0:
			method = "HEAD"
		case 1, 2:
			method = "POST"
		}
		p := diffPattern(rng)
		if seen[method+" "+p] {
			continue
		}
		seen[method+" "+p] = true
		routes = append(routes, diffRoute{method: method, pattern: p, async: rng.IntN(3) == 0})
	}
	return routes
}

// diffRequests derives requests from the patterns (instantiated, truncated,
// extended) and from random segments, with trailing and repeated slashes.
func diffRequests(rng *rand.Rand, routes []diffRoute) []string {
	var out []string
	seg := func() string {
		switch rng.IntN(3) {
		case 0:
			return diffValues[rng.IntN(len(diffValues))]
		case 1:
			return diffLiterals[rng.IntN(len(diffLiterals))]
		default:
			l := diffLiterals[rng.IntN(len(diffLiterals))]
			return l[:rng.IntN(len(l)+1)]
		}
	}
	finish := func(segs []string) string {
		p := "/" + strings.Join(segs, "/")
		switch rng.IntN(8) {
		case 0:
			p += "/"
		case 1:
			p = strings.Replace(p, "/", "//", 1+rng.IntN(2))
		}
		return p
	}
	for range 40 {
		var segs []string
		if len(routes) > 0 && rng.IntN(4) != 0 {
			pat := routes[rng.IntN(len(routes))].pattern
			for _, s := range strings.Split(strings.TrimPrefix(pat, "/"), "/") {
				switch {
				case strings.HasPrefix(s, ":"):
					segs = append(segs, seg())
				case s == "*c":
					for range rng.IntN(3) {
						segs = append(segs, seg())
					}
				case s == "":
				default:
					switch rng.IntN(5) {
					case 0:
						segs = append(segs, s[:rng.IntN(len(s)+1)])
					case 1:
						segs = append(segs, s+"x")
					default:
						segs = append(segs, s)
					}
				}
			}
			if rng.IntN(4) == 0 {
				segs = append(segs, seg())
			}
		} else {
			for range rng.IntN(4) {
				segs = append(segs, seg())
			}
		}
		out = append(out, finish(segs))
	}
	return out
}

// refMatch reports whether pattern matches the cleaned request (both without
// their leading slash) and the parameters it binds.
func refMatch(pattern, req string) ([]Param, bool) {
	var params []Param
	pi, qi := 0, 0
	for pi < len(pattern) {
		switch pattern[pi] {
		case ':':
			end := strings.IndexByte(pattern[pi:], '/')
			if end < 0 {
				end = len(pattern) - pi
			}
			segEnd := strings.IndexByte(req[qi:], '/')
			if segEnd < 0 {
				segEnd = len(req) - qi
			}
			if segEnd == 0 {
				return nil, false
			}
			params = append(params, Param{Key: pattern[pi+1 : pi+end], Value: req[qi : qi+segEnd]})
			pi += end
			qi += segEnd
		case '*':
			value := ""
			if qi < len(req) {
				value = "/" + req[qi:]
			}
			return append(params, Param{Key: pattern[pi+1:], Value: value}), true
		default:
			if qi >= len(req) || req[qi] != pattern[pi] {
				return nil, false
			}
			pi++
			qi++
		}
	}
	return params, qi == len(req)
}

// refBetter reports whether pattern a is preferred to b, both of which match
// the same request.
func refBetter(a, b string) bool {
	class := func(s string, i int) int {
		switch {
		case i >= len(s):
			return -1
		case s[i] == ':':
			return 1
		case s[i] == '*':
			return 2
		default:
			return 0
		}
	}
	for i := 0; i < max(len(a), len(b)); i++ {
		if i < len(a) && i < len(b) && a[i] == b[i] {
			continue
		}
		return class(a, i) < class(b, i)
	}
	return false
}

// refFind returns the best route of method for the request path, as the router
// would take it from the wire.
func refFind(routes []diffRoute, method, path string) (diffRoute, []Param, bool) {
	clean := cleanPath(path)
	var best diffRoute
	var bestParams []Param
	found := false
	for _, rt := range routes {
		if rt.method != method {
			continue
		}
		var params []Param
		var ok bool
		if clean == "/" {
			ok = rt.pattern == "/"
		} else {
			params, ok = refMatch(strings.TrimPrefix(rt.pattern, "/"), strings.TrimPrefix(clean, "/"))
		}
		if ok && (!found || refBetter(rt.pattern, best.pattern)) {
			best, bestParams, found = rt, params, true
		}
	}
	return best, bestParams, found
}

func diffCheck(t *testing.T, seed uint64, routes []diffRoute, requests []string) {
	t.Helper()
	build := func(order []diffRoute) *router {
		r := newRouter()
		for _, rt := range order {
			as := asyncOff
			if rt.async {
				as = asyncOn
			}
			r.addRouteWithAsync(rt.method, rt.pattern, []HandlerFunc{noopHandler}, as)
		}
		return r
	}
	rng := rand.New(rand.NewPCG(seed, 7))
	routers := []*router{build(routes)}
	for range 3 {
		shuffled := slices.Clone(routes)
		rng.Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })
		routers = append(routers, build(shuffled))
	}
	describe := func() string {
		var sb strings.Builder
		for _, rt := range routes {
			fmt.Fprintf(&sb, "\n  %s %s async=%v", rt.method, rt.pattern, rt.async)
		}
		return sb.String()
	}
	for _, path := range requests {
		for _, method := range []string{"GET", "POST", "HEAD"} {
			want, wantParams, wantOK := refFind(routes, method, path)
			wantAsync := wantOK && want.async
			if !wantOK && method == "HEAD" {
				want, wantParams, wantOK = refFind(routes, "GET", path)
				wantAsync = wantOK && want.async
			}
			for i, r := range routers {
				var params Params
				handlers, fp, _ := r.find(method, path, &params)
				if handlers == nil && method == "HEAD" {
					params = params[:0]
					handlers, fp, _ = r.findHEADAsGET(path, &params, 0)
				}
				if (handlers != nil) != wantOK || (wantOK && fp != want.pattern) {
					t.Fatalf("seed %d order %d: %s %q reached %q (found=%v), reference %q (found=%v); routes:%s",
						seed, i, method, path, fp, handlers != nil, want.pattern, wantOK, describe())
				}
				if wantOK && !slices.Equal([]Param(params), wantParams) {
					t.Fatalf("seed %d order %d: %s %q params %v, reference %v; routes:%s",
						seed, i, method, path, params, wantParams, describe())
				}
				if got := r.routeAsync(method, path); got != wantAsync {
					t.Fatalf("seed %d order %d: routeAsync(%s %q) = %v, reference %v (%q); routes:%s",
						seed, i, method, path, got, wantAsync, want.pattern, describe())
				}
			}
		}
		// The Allow list: every method with a route, HEAD for a GET route,
		// OPTIONS for a routed path.
		var wantAllow []string
		_, _, get := refFind(routes, "GET", path)
		_, _, post := refFind(routes, "POST", path)
		_, _, head := refFind(routes, "HEAD", path)
		if get {
			wantAllow = append(wantAllow, "GET")
		}
		if post {
			wantAllow = append(wantAllow, "POST")
		}
		if head || get {
			wantAllow = append(wantAllow, "HEAD")
		}
		if get || post || head {
			wantAllow = append(wantAllow, "OPTIONS")
		}
		for i, r := range routers {
			if got := r.allowedMethods(path, ""); !slices.Equal(got, wantAllow) {
				t.Fatalf("seed %d order %d: allowedMethods(%q) = %v, reference %v; routes:%s",
					seed, i, path, got, wantAllow, describe())
			}
		}
	}
}

func diffRun(t *testing.T, seed uint64) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 1))
	routes := diffRouteSet(rng)
	diffCheck(t, seed, routes, diffRequests(rng, routes))
}

// TestRouterDifferential runs the comparison for a fixed range of seeds, so it
// needs no -fuzz flag and is the same on every run.
func TestRouterDifferential(t *testing.T) {
	n := uint64(3000)
	if testing.Short() {
		n = 800
	}
	for seed := range n {
		diffRun(t, seed)
	}
}

func FuzzRouterDifferential(f *testing.F) {
	for _, seed := range []uint64{0, 1, 2, 3, 12345} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed uint64) { diffRun(t, seed) })
}
