package celeris

import (
	"slices"
	"strings"
	"testing"
)

// A static node that takes the whole request but holds no route (the shared
// prefix that two longer static routes split off) must not end the lookup: the
// parameter and catch-all siblings after it are tried, in that order, before
// the request is refused.

// routeSet registers each pattern on a router for GET, in the given order, with
// a handler that has its pattern as identity, and returns the router.
func routeSet(patterns ...string) *router {
	r := newRouter()
	for _, p := range patterns {
		r.addRoute("GET", p, []HandlerFunc{noopHandler})
	}
	return r
}

// lookup returns the pattern and parameters of the route GET path reaches
// ("" when it reaches none).
func lookup(r *router, path string) (string, map[string]string) {
	var params Params
	handlers, fp, _ := r.find("GET", path, &params)
	if handlers == nil {
		return "", nil
	}
	got := make(map[string]string, len(params))
	for _, p := range params {
		got[p.Key] = p.Value
	}
	return fp, got
}

type lookupCase struct {
	path    string
	pattern string
	params  map[string]string
}

func checkLookups(t *testing.T, r *router, cases []lookupCase) {
	t.Helper()
	for _, tc := range cases {
		pattern, params := lookup(r, tc.path)
		if pattern != tc.pattern {
			t.Errorf("GET %s reached %q, want %q", tc.path, pattern, tc.pattern)
			continue
		}
		if tc.pattern == "" {
			continue
		}
		if len(params) != len(tc.params) {
			t.Errorf("GET %s params = %v, want %v", tc.path, params, tc.params)
			continue
		}
		for k, v := range tc.params {
			if got, ok := params[k]; !ok || got != v {
				t.Errorf("GET %s params = %v, want %v", tc.path, params, tc.params)
				break
			}
		}
	}
}

func permutations(patterns []string) [][]string {
	if len(patterns) <= 1 {
		return [][]string{slices.Clone(patterns)}
	}
	var out [][]string
	for i := range patterns {
		rest := slices.Concat(patterns[:i], patterns[i+1:])
		for _, p := range permutations(rest) {
			out = append(out, append([]string{patterns[i]}, p...))
		}
	}
	return out
}

// checkAllOrders runs the cases once per registration order of the patterns:
// the result must not depend on the order.
func checkAllOrders(t *testing.T, patterns []string, cases []lookupCase) {
	t.Helper()
	for _, order := range permutations(patterns) {
		t.Run(strings.Join(order, " "), func(t *testing.T) {
			checkLookups(t, routeSet(order...), cases)
		})
	}
}

func TestSearchStaticPrefixFallsBackToParam(t *testing.T) {
	checkAllOrders(t, []string{"/users/settings", "/users/search", "/users/:id"}, []lookupCase{
		{"/users/se", "/users/:id", map[string]string{"id": "se"}},
		{"/users/s", "/users/:id", map[string]string{"id": "s"}},
		{"/users/sea", "/users/:id", map[string]string{"id": "sea"}},
		{"/users/sam", "/users/:id", map[string]string{"id": "sam"}},
		{"/users/settingsx", "/users/:id", map[string]string{"id": "settingsx"}},
		{"/users/searc", "/users/:id", map[string]string{"id": "searc"}},
		{"/users/42", "/users/:id", map[string]string{"id": "42"}},
		// A static match that succeeds still wins over the parameter.
		{"/users/settings", "/users/settings", map[string]string{}},
		{"/users/search", "/users/search", map[string]string{}},
		// No route, however the siblings are tried.
		{"/users/se/x", "", nil},
		{"/users/", "", nil},
		{"/users", "", nil},
	})
}

func TestSearchStaticPrefixFallsBackToCatchAll(t *testing.T) {
	checkAllOrders(t, []string{"/f/settings", "/f/search", "/f/*rest"}, []lookupCase{
		{"/f/se", "/f/*rest", map[string]string{"rest": "/se"}},
		{"/f/s", "/f/*rest", map[string]string{"rest": "/s"}},
		{"/f/se/x/y", "/f/*rest", map[string]string{"rest": "/se/x/y"}},
		{"/f/settings", "/f/settings", map[string]string{}},
		{"/f/search", "/f/search", map[string]string{}},
		{"/f/settings/x", "/f/*rest", map[string]string{"rest": "/settings/x"}},
		{"/f/x", "/f/*rest", map[string]string{"rest": "/x"}},
		{"/f/", "/f/*rest", map[string]string{"rest": "/"}},
	})
}

// A parameter sibling beats a catch-all sibling when both could answer.
func TestSearchStaticPrefixParamBeforeCatchAll(t *testing.T) {
	checkAllOrders(t, []string{"/g/settings", "/g/search", "/g/:id", "/g/*rest"}, []lookupCase{
		{"/g/se", "/g/:id", map[string]string{"id": "se"}},
		{"/g/se/more", "/g/*rest", map[string]string{"rest": "/se/more"}},
		{"/g/settings", "/g/settings", map[string]string{}},
		{"/g/other", "/g/:id", map[string]string{"id": "other"}},
	})
}

// A prefix node with its own catch-all child.
func TestSearchPrefixNodeWithCatchAllChild(t *testing.T) {
	checkAllOrders(t, []string{"/a/settings", "/a/search", "/a/se/*rest", "/a/:id"}, []lookupCase{
		{"/a/se", "/a/:id", map[string]string{"id": "se"}},
		{"/a/se/", "/a/se/*rest", map[string]string{"rest": "/"}},
		{"/a/se/x", "/a/se/*rest", map[string]string{"rest": "/x"}},
		{"/a/settings", "/a/settings", map[string]string{}},
		{"/a/sex", "/a/:id", map[string]string{"id": "sex"}},
	})
}

func TestSearchBacktrackNested(t *testing.T) {
	checkAllOrders(t, []string{"/a/settings/x", "/a/search/y", "/a/:id/z", "/a/:id"}, []lookupCase{
		{"/a/se/z", "/a/:id/z", map[string]string{"id": "se"}},
		{"/a/se", "/a/:id", map[string]string{"id": "se"}},
		{"/a/settings/z", "/a/:id/z", map[string]string{"id": "settings"}},
		{"/a/settings/x", "/a/settings/x", map[string]string{}},
		{"/a/search/y", "/a/search/y", map[string]string{}},
		{"/a/search/z", "/a/:id/z", map[string]string{"id": "search"}},
		{"/a/settings", "/a/:id", map[string]string{"id": "settings"}},
		{"/a/search/q", "", nil},
	})
}

// A parameter, then static siblings that share a prefix, then a parameter.
func TestSearchBacktrackParamThenStatic(t *testing.T) {
	checkAllOrders(t, []string{"/p/:id/settings", "/p/:id/search", "/p/:id/:name"}, []lookupCase{
		{"/p/1/se", "/p/:id/:name", map[string]string{"id": "1", "name": "se"}},
		{"/p/1/s", "/p/:id/:name", map[string]string{"id": "1", "name": "s"}},
		{"/p/1/settings", "/p/:id/settings", map[string]string{"id": "1"}},
		{"/p/1/search", "/p/:id/search", map[string]string{"id": "1"}},
		{"/p/1/settingsx", "/p/:id/:name", map[string]string{"id": "1", "name": "settingsx"}},
		{"/p/1", "", nil},
	})
}

// Deeper trees: several levels of shared prefixes, each one with a parameter
// fallback, and a failure two levels below the point the match started at.
func TestSearchBacktrackDeep(t *testing.T) {
	checkAllOrders(t, []string{
		"/v1/users/settings/profile",
		"/v1/users/search/results",
		"/v1/users/:id/profile",
		"/v1/:kind/search",
	}, []lookupCase{
		{"/v1/users/se/profile", "/v1/users/:id/profile", map[string]string{"id": "se"}},
		{"/v1/users/settings/profile", "/v1/users/settings/profile", map[string]string{}},
		{"/v1/users/search/results", "/v1/users/search/results", map[string]string{}},
		{"/v1/users/search/profile", "/v1/users/:id/profile", map[string]string{"id": "search"}},
		// users/ matches statically, nothing under it answers "search", so the
		// request goes back to the parameter that stands for "users".
		{"/v1/users/search", "/v1/:kind/search", map[string]string{"kind": "users"}},
		{"/v1/users/se", "", nil},
		{"/v1/orders/search", "/v1/:kind/search", map[string]string{"kind": "orders"}},
	})
}

// A parameter that was matched and then abandoned leaves nothing in Params.
func TestSearchBacktrackLeavesNoStaleParams(t *testing.T) {
	r := routeSet("/x/:a/settings", "/x/:a/search", "/x/:a/:c/d", "/x/:a/:c", "/x/*rest")
	var params Params
	handlers, fp, _ := r.find("GET", "/x/1/se", &params)
	if handlers == nil || fp != "/x/:a/:c" {
		t.Fatalf("GET /x/1/se reached %q", fp)
	}
	if len(params) != 2 || params[0] != (Param{"a", "1"}) || params[1] != (Param{"c", "se"}) {
		t.Errorf("params = %v, want a=1 c=se", params)
	}
	// :a and :c are both taken and both given up before the catch-all answers.
	params = params[:0]
	handlers, fp, _ = r.find("GET", "/x/1/se/zz", &params)
	if handlers == nil || fp != "/x/*rest" {
		t.Fatalf("GET /x/1/se/zz reached %q", fp)
	}
	if len(params) != 1 || params[0] != (Param{"rest", "/1/se/zz"}) {
		t.Errorf("params = %v, want rest=/1/se/zz only", params)
	}
}

// HEAD is answered by the GET route, OPTIONS and the Allow header of a 405 see
// the same route, and the dispatch decision the engines ask for agrees.
func TestSearchBacktrackHEADOPTIONSAndAllow(t *testing.T) {
	s := New(Config{})
	s.GET("/users/settings", noopHandler)
	s.GET("/users/search", noopHandler)
	s.GET("/users/:id", noopHandler).Async()
	s.POST("/users/:id/follow", noopHandler)
	r := s.router

	var params Params
	handlers, fp, _ := r.find("HEAD", "/users/se", &params)
	if handlers != nil {
		t.Fatalf("find(HEAD) is the exact lookup, got %q", fp)
	}
	params = params[:0]
	handlers, fp, _ = r.findHEADAsGET("/users/se", &params, 0)
	if handlers == nil || fp != "/users/:id" || len(params) != 1 || params[0].Value != "se" {
		t.Errorf("HEAD /users/se reached %q with %v, want /users/:id with id=se", fp, params)
	}

	if got := r.allowedMethods("/users/se", ""); !slices.Equal(got, []string{"GET", "HEAD", "OPTIONS"}) {
		t.Errorf("Allow for /users/se = %v, want GET, HEAD, OPTIONS", got)
	}
	if got := r.allowedMethods("/users/se/follow", ""); !slices.Equal(got, []string{"POST", "OPTIONS"}) {
		t.Errorf("Allow for /users/se/follow = %v, want POST, OPTIONS", got)
	}
	if got := r.allowedMethods("/users/settings", ""); !slices.Equal(got, []string{"GET", "HEAD", "OPTIONS"}) {
		t.Errorf("Allow for /users/settings = %v, want GET, HEAD, OPTIONS", got)
	}

	a := &routerAdapter{server: s}
	for _, tc := range []struct {
		method, target string
		want           bool
	}{
		{"GET", "/users/se", true},
		{"GET", "/users/se?x=/users/settings", true},
		{"HEAD", "/users/se", true},
		{"HEAD", "/users/se?a=1", true},
		{"GET", "/users/settings", false},
		{"POST", "/users/se", false},
	} {
		if got := a.RouteAsync(tc.method, tc.target); got != tc.want {
			t.Errorf("RouteAsync(%s %s) = %v, want %v", tc.method, tc.target, got, tc.want)
		}
	}
}

// A request that matches no route through the shared prefix is still a 404, and
// one for another method is a 405 whose Allow names the method that answers.
func TestSearchPrefixNodeStillNotFound(t *testing.T) {
	r := routeSet("/users/settings", "/users/search")
	for _, p := range []string{"/users/se", "/users/s", "/users/sea", "/users/settingsx"} {
		if fp, _ := lookup(r, p); fp != "" {
			t.Errorf("GET %s reached %q, want no route", p, fp)
		}
		if got := r.allowedMethods(p, ""); got != nil {
			t.Errorf("Allow for %s = %v, want none", p, got)
		}
	}
}
