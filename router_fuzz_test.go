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
// text and never builds a tree: it collapses repeated slashes (and keeps a
// trailing slash), then a pattern matches a request when its literal bytes
// equal the request's, each :name takes the whole next segment (at least one
// byte) and a *name takes the rest of the path with its leading slash ("/" when
// the request ends at the prefix, also at the root: /*all answers "/"); of the patterns that match, the one that has
// a literal byte where the other has a parameter, and a parameter where the
// other has a catch-all, wins at their first difference (a pattern that ends
// there beats one that goes on). That is the precedence the router documents,
// whatever the order the routes were registered in. Three kinds of route are
// refused at registration: a pattern with a repeated slash or with a catch-all
// inside a segment (refInvalid), and a route whose parameter has another name
// than a parameter of an earlier route of the same method at the same place
// (refConflict), so every set that registers has one name at each place.

var diffLiterals = []string{"s", "se", "sea", "set", "search", "settings", "a", "ab", "abc", "users", "files"}

var diffValues = []string{"se", "s", "42", "settings", "x", "a", "sea", "searc"}

// diffRoute is one registered route of a random set.
type diffRoute struct {
	method  string
	pattern string
	async   bool
}

// diffParamName names the parameter that follows prefix in a random pattern.
// The name depends on the text before it only, so two patterns that share that
// text share the name, and sets built from it never conflict.
func diffParamName(prefix string, depth int) string {
	h := 0
	for i := 0; i < len(prefix); i++ {
		h = h*31 + int(prefix[i])
	}
	if h%3 == 0 {
		return fmt.Sprintf("q%d", depth)
	}
	return fmt.Sprintf("p%d", depth)
}

// diffPattern builds a random pattern from literal segments, parameters (named
// by diffParamName), and sometimes a trailing catch-all or trailing slash.
func diffPattern(rng *rand.Rand) string {
	depth := rng.IntN(4)
	var b strings.Builder
	for i := range depth {
		b.WriteByte('/')
		if rng.IntN(3) == 0 {
			fmt.Fprintf(&b, ":%s", diffParamName(b.String(), i))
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

// diffNamedPattern is diffPattern with the parameter names drawn at random,
// parameters that start inside a segment ("/ab:x") and catch-alls that do too
// ("/ab*c"), so two patterns can put different names at one place.
func diffNamedPattern(rng *rand.Rand) string {
	names := []string{"id", "name", "x"}
	var b strings.Builder
	for range 1 + rng.IntN(3) {
		b.WriteByte('/')
		switch rng.IntN(5) {
		case 0, 1:
			b.WriteString(":" + names[rng.IntN(len(names))])
		case 2:
			b.WriteString(diffLiterals[rng.IntN(len(diffLiterals))] + ":" + names[rng.IntN(len(names))])
		default:
			b.WriteString(diffLiterals[rng.IntN(len(diffLiterals))])
		}
	}
	switch rng.IntN(10) {
	case 0:
		b.WriteString("/*c")
	case 1:
		b.WriteByte('/')
	case 2:
		b.WriteString("*c")
	case 3:
		b.WriteString("//" + diffLiterals[rng.IntN(len(diffLiterals))])
	case 4:
		b = strings.Builder{}
		b.WriteString("/*c")
	}
	return b.String()
}

func diffRouteSet(rng *rand.Rand, pattern func(*rand.Rand) string) []diffRoute {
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
		p := pattern(rng)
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
		case 2:
			p += "//"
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
				case strings.HasPrefix(s, "*"):
					for range rng.IntN(3) {
						segs = append(segs, seg())
					}
				case strings.ContainsAny(s, ":*"):
					segs = append(segs, s[:strings.IndexAny(s, ":*")]+seg())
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

// refClean collapses runs of slashes to one and nothing else: the trailing
// slash stays. It is written out here so the reference does not borrow the
// router's own cleanPath.
func refClean(path string) string {
	var b []byte
	for i := 0; i < len(path); i++ {
		if path[i] == '/' && i > 0 && path[i-1] == '/' {
			continue
		}
		b = append(b, path[i])
	}
	return string(b)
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
			return append(params, Param{Key: pattern[pi+1:], Value: "/" + req[qi:]}), true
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

// refInvalid reports whether a pattern is refused whatever the tree holds: it
// has a repeated slash, or a catch-all that does not follow a slash (a catch-all
// is a whole last segment).
func refInvalid(pattern string) bool {
	if strings.Contains(pattern, "//") {
		return true
	}
	i := strings.IndexByte(pattern, '*')
	return i > 0 && pattern[i-1] != '/'
}

// refConflict reports whether two patterns of one method put a parameter at
// the same place under different names: they have the same bytes up to a ':'
// in both, and the name that follows differs. ("/u/:id/:x" and "/u/:name/b",
// "/a:x" and "/a:y"; not "/ab:x" and "/a:y", whose parameters follow
// different text, nor "/u/:id" and "/u/:id/a", which share a name.)
func refConflict(a, b string) bool {
	name := func(s string, k int) string {
		end := strings.IndexByte(s[k:], '/')
		if end < 0 {
			return s[k:]
		}
		return s[k : k+end]
	}
	for k := 0; k < len(a) && k < len(b) && a[k] == b[k]; k++ {
		if a[k] == '*' {
			return false
		}
		if a[k] == ':' && name(a, k) != name(b, k) {
			return true
		}
	}
	return false
}

// refFind returns the best route of method for the request path, as the router
// would take it from the wire.
func refFind(routes []diffRoute, method, path string) (diffRoute, []Param, bool) {
	clean := refClean(path)
	var best diffRoute
	var bestParams []Param
	found := false
	for _, rt := range routes {
		if rt.method != method {
			continue
		}
		var params []Param
		var ok bool
		params, ok = refMatch(strings.TrimPrefix(rt.pattern, "/"), strings.TrimPrefix(clean, "/"))
		if ok && (!found || refBetter(rt.pattern, best.pattern)) {
			best, bestParams, found = rt, params, true
		}
	}
	return best, bestParams, found
}

// recoverMsg runs f and returns the text of its panic, "" when it does not.
func recoverMsg(f func()) (msg string) {
	defer func() {
		if v := recover(); v != nil {
			msg = fmt.Sprint(v)
		}
	}()
	f()
	return ""
}

// diffRegister registers routes in order, as a program would. A route that the
// reference says conflicts with an earlier one of its method must panic with a
// message that names both routes, and then leaves the router as it was; a route
// that refInvalid says is invalid must panic with a message that names its
// pattern and the reason, and register nothing; any
// other route must register. It returns the router and the routes it took.
func diffRegister(t *testing.T, label string, order []diffRoute) (*router, []diffRoute) {
	t.Helper()
	r := newRouter()
	var taken []diffRoute
	for _, rt := range order {
		if refInvalid(rt.pattern) {
			msg := recoverMsg(func() { r.addRouteWithAsync(rt.method, rt.pattern, []HandlerFunc{noopHandler}, asyncOff) })
			if !strings.Contains(msg, `"`+rt.pattern+`"`) || !strings.Contains(msg, "repeated slash") && !strings.Contains(msg, "whole last segment") {
				t.Fatalf("%s: %s %s must be refused with a panic that names the pattern and the reason, got %q", label, rt.method, rt.pattern, msg)
			}
			continue
		}
		var with []string
		for _, e := range taken {
			if e.method == rt.method && refConflict(e.pattern, rt.pattern) {
				with = append(with, e.pattern)
			}
		}
		as := asyncOff
		if rt.async {
			as = asyncOn
		}
		msg := recoverMsg(func() { r.addRouteWithAsync(rt.method, rt.pattern, []HandlerFunc{noopHandler}, as) })
		switch {
		case len(with) == 0 && msg != "":
			t.Fatalf("%s: %s %s was refused: %s", label, rt.method, rt.pattern, msg)
		case len(with) > 0 && msg == "":
			t.Fatalf("%s: %s %s registered beside %v, which the reference refuses", label, rt.method, rt.pattern, with)
		case len(with) > 0:
			named := false
			for _, e := range with {
				named = named || strings.Contains(msg, rt.method+" "+e)
			}
			if !strings.Contains(msg, rt.method+" "+rt.pattern) || !named {
				t.Fatalf("%s: the panic for %s %s does not name both routes (%v): %s", label, rt.method, rt.pattern, with, msg)
			}
		default:
			taken = append(taken, rt)
		}
	}
	// Every tree the differentials build has the shape search relies on.
	checkTreeShape(t, label, r)
	return r, taken
}

// diffCompare checks router r, which holds exactly routes, against the
// reference for every request and method: the route, its parameters, its
// dispatch mode, and the Allow list.
func diffCompare(t *testing.T, label string, r *router, routes []diffRoute, requests []string) {
	t.Helper()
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
			var params Params
			handlers, fp, _ := r.find(method, path, &params)
			if handlers == nil && method == "HEAD" {
				params = params[:0]
				handlers, fp, _ = r.findHEADAsGET(path, &params, 0)
			}
			if (handlers != nil) != wantOK || (wantOK && fp != want.pattern) {
				t.Fatalf("%s: %s %q reached %q (found=%v), reference %q (found=%v); routes:%s",
					label, method, path, fp, handlers != nil, want.pattern, wantOK, describe())
			}
			if wantOK && !slices.Equal([]Param(params), wantParams) {
				t.Fatalf("%s: %s %q params %v, reference %v; routes:%s", label, method, path, params, wantParams, describe())
			}
			if got := r.routeAsync(method, path); got != wantAsync {
				t.Fatalf("%s: routeAsync(%s %q) = %v, reference %v (%q); routes:%s",
					label, method, path, got, wantAsync, want.pattern, describe())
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
		if got := r.allowedMethods(path, ""); !slices.Equal(got, wantAllow) {
			t.Fatalf("%s: allowedMethods(%q) = %v, reference %v; routes:%s", label, path, got, wantAllow, describe())
		}
	}
}

// diffCheck registers routes in the given order and in three shuffles, and
// compares each router with the reference. diffRegister accounts for refused
// registrations, so a set with conflicting names is compared as far as each
// order took it.
func diffCheck(t *testing.T, seed uint64, routes []diffRoute, requests []string) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 7))
	order := slices.Clone(routes)
	for i := range 4 {
		if i > 0 {
			rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
		}
		label := fmt.Sprintf("seed %d order %d", seed, i)
		r, taken := diffRegister(t, label, order)
		diffCompare(t, label, r, taken, requests)
	}
}

func diffRun(t *testing.T, seed uint64) {
	t.Helper()
	rng := rand.New(rand.NewPCG(seed, 1))
	routes := diffRouteSet(rng, diffPattern)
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

// TestRouterDifferentialParamNames draws the parameter names at random, with
// parameters and catch-alls inside a segment, so that sets with two names at one
// place come up often: the reference says which registrations are refused, and
// the router must refuse those, in every order tried, and answer like the
// reference with the rest.
func TestRouterDifferentialParamNames(t *testing.T) {
	n := uint64(2000)
	if testing.Short() {
		n = 500
	}
	refused := 0
	for seed := range n {
		rng := rand.New(rand.NewPCG(seed, 3))
		routes := diffRouteSet(rng, diffNamedPattern)
		requests := diffRequests(rng, routes)
		for i := range 4 {
			order := slices.Clone(routes)
			if i > 0 {
				rng.Shuffle(len(order), func(i, j int) { order[i], order[j] = order[j], order[i] })
			}
			label := fmt.Sprintf("names seed %d order %d", seed, i)
			r, taken := diffRegister(t, label, order)
			refused += len(order) - len(taken)
			diffCompare(t, label, r, taken, requests)
		}
	}
	if refused == 0 {
		t.Fatal("no registration was refused: the generator no longer produces conflicting names")
	}
}

// TestRouterDifferentialAllOrders registers small sets in every order (all 120
// orders of five routes, all 720 of six) and compares each router with the
// reference, so the answer for a set cannot depend on the order it was built
// in. A set with a name conflict is refused at the same pair of routes
// whichever of the two comes second.
func TestRouterDifferentialAllOrders(t *testing.T) {
	sets := [][]string{
		{"/users/settings", "/users/search", "/users/:p1", "/users/se", "/users/*c", "/:p0/:p1"},
		{"/a", "/ab", "/abc/:x", "/a/:b", "/*all", "/ab/*rest"},
		{"/a", "/a//b", "/b*c", "/*all", "/:id", "/"},
		{"/files/*rest", "/files/", "/files/a/", "/files/:n", "/files/:n/", "/"},
		{"/u/:id/:x", "/u/:name/static", "/u/:id/static", "/u/:id", "/u/a"},
		{"/a:x", "/a:y", "/ab:x", "/a", "/ab"},
	}
	seeds := uint64(60)
	if testing.Short() {
		seeds = 15
	}
	for seed := range seeds {
		rng := rand.New(rand.NewPCG(seed, 5))
		var routes []diffRoute
		for _, p := range diffRouteSet(rng, diffPattern) {
			if p.method == "GET" && len(routes) < 5 {
				routes = append(routes, p)
			}
		}
		sets = append(sets, nil)
		for _, rt := range routes {
			sets[len(sets)-1] = append(sets[len(sets)-1], rt.pattern)
		}
	}
	for si, set := range sets {
		var routes []diffRoute
		for i, p := range set {
			routes = append(routes, diffRoute{method: "GET", pattern: p, async: i%2 == 0})
		}
		rng := rand.New(rand.NewPCG(uint64(si), 9))
		requests := diffRequests(rng, routes)[:24]
		perm := slices.Clone(routes)
		var each func(k int)
		count := 0
		each = func(k int) {
			if k == len(perm) {
				count++
				label := fmt.Sprintf("set %d order %d", si, count)
				r, taken := diffRegister(t, label, perm)
				diffCompare(t, label, r, taken, requests)
				return
			}
			for i := k; i < len(perm); i++ {
				perm[k], perm[i] = perm[i], perm[k]
				each(k + 1)
				perm[k], perm[i] = perm[i], perm[k]
			}
		}
		each(0)
	}
}

func FuzzRouterDifferential(f *testing.F) {
	for _, seed := range []uint64{0, 1, 2, 3, 12345} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, seed uint64) { diffRun(t, seed) })
}
