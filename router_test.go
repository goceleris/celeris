package celeris

import (
	"bytes"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// ---- from group_prefix_join_test.go ----

// A group prefix that ends in "/" and a path that starts with "/" meet in one
// slash, however the group or the path is spelled.
func TestGroupPrefixJoin(t *testing.T) {
	for _, tc := range []struct {
		name  string
		build func(s *Server) *Route
		want  string
	}{
		{"prefix slash, path slash", func(s *Server) *Route { return s.Group("/h/").GET("/x", noopHandler) }, "/h/x"},
		{"prefix, path slash", func(s *Server) *Route { return s.Group("/h").GET("/x", noopHandler) }, "/h/x"},
		{"prefix slash, path", func(s *Server) *Route { return s.Group("/h/").GET("x", noopHandler) }, "/h/x"},
		{"empty path keeps the prefix", func(s *Server) *Route { return s.Group("/h").GET("", noopHandler) }, "/h"},
		{"empty path keeps the prefix slash", func(s *Server) *Route { return s.Group("/h/").GET("", noopHandler) }, "/h/"},
		{"path slash keeps its slash", func(s *Server) *Route { return s.Group("/h").GET("/", noopHandler) }, "/h/"},
		{"prefix slash, path slash only", func(s *Server) *Route { return s.Group("/h/").GET("/", noopHandler) }, "/h/"},
		{"trailing slash on the path", func(s *Server) *Route { return s.Group("/h/").GET("/x/", noopHandler) }, "/h/x/"},
		{"root prefix", func(s *Server) *Route { return s.Group("/").GET("/x", noopHandler) }, "/x"},
		{"empty prefix", func(s *Server) *Route { return s.Group("").GET("/x", noopHandler) }, "/x"},
		{"parameter after a prefix slash", func(s *Server) *Route { return s.Group("/h/").GET("/:id/y", noopHandler) }, "/h/:id/y"},
		{"nested, slashes at every join", func(s *Server) *Route {
			return s.Group("/a/").Group("/b/").Group("/c/").GET("/x", noopHandler)
		}, "/a/b/c/x"},
		{"nested, no slashes", func(s *Server) *Route { return s.Group("/a").Group("/b").GET("/x", noopHandler) }, "/a/b/x"},
		{"nested, sub-group without a leading slash", func(s *Server) *Route { return s.Group("/a/").Group("b/").GET("x", noopHandler) }, "/a/b/x"},
		{"nested, root sub-group", func(s *Server) *Route { return s.Group("/a/").Group("/").GET("/x", noopHandler) }, "/a/x"},
		{"nested, empty sub-group", func(s *Server) *Route { return s.Group("/a/").Group("").GET("/x", noopHandler) }, "/a/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := New(Config{})
			tc.build(s)
			routes := s.Routes()
			if len(routes) != 1 || routes[0].Path != tc.want {
				t.Fatalf("registered %v, want %q", routes, tc.want)
			}
		})
	}
}

// Every registration method on a group goes through the same join.
func TestGroupPrefixJoinAllMethods(t *testing.T) {
	s := New(Config{})
	g := s.Group("/h/")
	g.GET("/get", noopHandler)
	g.POST("/post", noopHandler)
	g.PUT("/put", noopHandler)
	g.DELETE("/delete", noopHandler)
	g.PATCH("/patch", noopHandler)
	g.HEAD("/head", noopHandler)
	g.OPTIONS("/options", noopHandler)
	g.Handle("PURGE", "/purge", noopHandler)
	g.Any("/any", noopHandler)
	g.Static("/assets/", ".")
	g.Group("/sub/").GET("/x", noopHandler)
	var got []string
	for _, ri := range s.Routes() {
		got = append(got, ri.Method+" "+ri.Path)
	}
	slices.Sort(got)
	want := []string{
		"DELETE /h/any", "DELETE /h/delete",
		"GET /h/any", "GET /h/assets/*filepath", "GET /h/get", "GET /h/sub/x",
		"HEAD /h/any", "HEAD /h/head",
		"OPTIONS /h/any", "OPTIONS /h/options",
		"PATCH /h/any", "PATCH /h/patch",
		"POST /h/any", "POST /h/post",
		"PURGE /h/purge",
		"PUT /h/any", "PUT /h/put",
	}
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("registered\n%v\nwant\n%v", got, want)
	}
}

// The route a "/"-ending prefix registers is the one a request reaches, and the
// "//" spelling still reaches it (the router collapses repeated slashes inside
// a request path).
func TestGroupPrefixTrailingSlashIsReached(t *testing.T) {
	s := New(Config{})
	s.Group("/h/").GET("/x", noopHandler)
	s.Group("/k/").GET("/", noopHandler)
	s.Group("/m/").GET("/:id", noopHandler)
	s.Group("/n/").Group("/o/").GET("/files/*rest", noopHandler)
	r := s.router
	checkLookups(t, r, []lookupCase{
		{"/h/x", "/h/x", map[string]string{}},
		{"/h//x", "/h/x", map[string]string{}},
		{"/k/", "/k/", map[string]string{}},
		{"/h/y", "", nil},
		// A parameter route is never in the exact-match table: before, no
		// spelling of the request reached /m//:id at all.
		{"/m/5", "/m/:id", map[string]string{"id": "5"}},
		{"/m//5", "/m/:id", map[string]string{"id": "5"}},
		{"/n/o/files/a/b", "/n/o/files/*rest", map[string]string{"rest": "/a/b"}},
	})
}

// ---- from router_backtrack_test.go ----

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

// ---- from router_catchall_name_test.go ----

// captureWarnings routes the default slog logger to a buffer for the test.
func captureWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// A second catch-all registered at the same position replaces the first
// handler, and from then on the parameter has the second name.
func TestSecondCatchAllTakesTheNewName(t *testing.T) {
	warnings := captureWarnings(t)
	var ran string
	r := newRouter()
	r.addRoute("GET", "/f/*a", []HandlerFunc{func(_ *Context) error { ran = "a"; return nil }})
	r.addRoute("GET", "/f/*b", []HandlerFunc{func(_ *Context) error { ran = "b"; return nil }})

	var params Params
	handlers, fp, _ := r.find("GET", "/f/x/y", &params)
	if handlers == nil {
		t.Fatal("no route for /f/x/y")
	}
	_ = handlers[0](nil)
	if ran != "b" {
		t.Errorf("handler = %q, want the second registration's", ran)
	}
	if fp != "/f/*b" {
		t.Errorf("fullPath = %q, want /f/*b", fp)
	}
	if len(params) != 1 || params[0] != (Param{Key: "b", Value: "/x/y"}) {
		t.Errorf("params = %v, want b=/x/y", params)
	}
	if !strings.Contains(warnings.String(), "duplicate route registration; previous handler overwritten") {
		t.Errorf("no duplicate-registration warning: %q", warnings.String())
	}
	// The exact /f/ request reads the new name too.
	params = params[:0]
	if handlers, _, _ = r.find("GET", "/f/", &params); handlers == nil || len(params) != 1 || params[0] != (Param{Key: "b", Value: "/"}) {
		t.Errorf("GET /f/ params = %v, want b=/", params)
	}
	if routes := r.walk(); len(routes) != 1 || routes[0].Path != "/f/*b" {
		t.Errorf("walk() = %v, want the one route /f/*b", routes)
	}
}

// The same name again changes nothing but the handler, and a catch-all under a
// different prefix is not touched.
func TestCatchAllSameNameAndOtherPrefixes(t *testing.T) {
	r := newRouter()
	for _, p := range []string{"/f/*a", "/f/*a", "/g/*a", "/f/x/*z"} {
		r.addRoute("GET", p, []HandlerFunc{noopHandler})
	}
	r.addRoute("GET", "/f/*b", []HandlerFunc{noopHandler})
	checkLookups(t, r, []lookupCase{
		{"/f/q", "/f/*b", map[string]string{"b": "/q"}},
		{"/g/q", "/g/*a", map[string]string{"a": "/q"}},
		{"/f/x/q", "/f/x/*z", map[string]string{"z": "/q"}},
	})
}

// Through a server, the handler reads the parameter under the new name.
func TestSecondCatchAllNameThroughServer(t *testing.T) {
	captureWarnings(t)
	s := New(Config{})
	s.GET("/f/*a", noopHandler)
	s.GET("/f/*b", noopHandler)
	routes := s.Routes()
	if len(routes) != 1 || routes[0].Path != "/f/*b" {
		t.Fatalf("Routes() = %v, want /f/*b only", routes)
	}
}

// ---- from router_catchall_value_test.go ----

// A catch-all value has one form (see the Routing section of the package
// documentation).

// A catch-all value is the rest of the path with its leading slash, at the
// prefix as below it.
func TestCatchAllValueHasOneForm(t *testing.T) {
	r := routeSet("/files/*rest", "/a/b/*tail")
	checkLookups(t, r, []lookupCase{
		{"/files/", "/files/*rest", map[string]string{"rest": "/"}},
		{"/files//", "/files/*rest", map[string]string{"rest": "/"}},
		{"/files/a", "/files/*rest", map[string]string{"rest": "/a"}},
		{"/files/a/b", "/files/*rest", map[string]string{"rest": "/a/b"}},
		{"/files/a/", "/files/*rest", map[string]string{"rest": "/a/"}},
		{"/a/b/", "/a/b/*tail", map[string]string{"tail": "/"}},
		{"/a/b/c", "/a/b/*tail", map[string]string{"tail": "/c"}},
		{"/files", "", nil},
	})
	// Through a handler, under another name, behind a static prefix node.
	s := New(Config{})
	s.GET("/f/settings", noopHandler)
	s.GET("/f/search", noopHandler)
	s.GET("/f/*rest", func(c *Context) error { return c.String(200, "[%s]", c.Param("rest")) })
	for path, want := range map[string]string{"/f/": "[/]", "/f/se": "[/se]", "/f/x/y": "[/x/y]"} {
		if got := serve421(t, s, "GET", path); got.body != want {
			t.Errorf("GET %s body %q, want %q", path, got.body, want)
		}
	}
}

// Static at the exact prefix: its tail is "/" now, where it was "", and both
// name the root of the directory, which Static answers as a missing file.
func TestStaticAtTheExactPrefix(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("A"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := New(Config{})
	s.Static("/assets", dir)
	g := s.Group("/g")
	g.Static("/assets", dir)
	// The exact prefix, however many slashes, is the directory: a 404.
	for _, p := range []string{"/assets/", "//assets//", "/g/assets/"} {
		if got := serve421(t, s, "GET", p); got.status != 404 {
			t.Errorf("GET %s = %d, want 404", p, got.status)
		}
	}
	if got := serve421(t, s, "GET", "/assets/a.txt"); got.status != 200 || got.body != "A" {
		t.Errorf("GET /assets/a.txt = %d %q, want 200 A", got.status, got.body)
	}
	if got := serve421(t, s, "GET", "/g/assets/a.txt"); got.status != 200 || got.body != "A" {
		t.Errorf("GET /g/assets/a.txt = %d %q, want 200 A", got.status, got.body)
	}
	// The directory is the same 404 at "/assets/" as at "/assets/.".
	if got := serve421(t, s, "GET", "/assets/."); got.status != 404 {
		t.Errorf("GET /assets/. = %d, want 404", got.status)
	}
	if got := serve421(t, s, "GET", "/assets"); got.status != 404 {
		t.Errorf("GET /assets = %d, want 404 (no route without the slash)", got.status)
	}
}

// BindParams and Param read the same value: a catch-all field is "/" at the
// exact prefix, where it was left unset (the empty value counts as absent).
func TestCatchAllValueThroughBindParams(t *testing.T) {
	s := New(Config{})
	s.GET("/files/*rest", func(c *Context) error {
		var in struct {
			Rest string `param:"rest"`
		}
		if err := c.BindParams(&in); err != nil {
			return err
		}
		return c.String(200, "[%s][%s]", in.Rest, c.Param("rest"))
	})
	for path, want := range map[string]string{"/files/": "[/][/]", "/files/a/b": "[/a/b][/a/b]"} {
		if got := serve421(t, s, "GET", path); got.body != want {
			t.Errorf("GET %s body %q, want %q", path, got.body, want)
		}
	}
}

// A catch-all at the root answers "/" with the value "/", as /files/*rest
// answers /files/; a route registered for "/" itself wins over it, and the
// other methods and the dispatch decision see it the same way.
func TestRootCatchAllAnswersTheRoot(t *testing.T) {
	r := routeSet("/*all")
	checkLookups(t, r, []lookupCase{
		{"/", "/*all", map[string]string{"all": "/"}},
		{"//", "/*all", map[string]string{"all": "/"}},
		{"/a", "/*all", map[string]string{"all": "/a"}},
		{"/a/b/", "/*all", map[string]string{"all": "/a/b/"}},
	})
	r = routeSet("/*all", "/")
	checkLookups(t, r, []lookupCase{
		{"/", "/", map[string]string{}},
		{"/a", "/*all", map[string]string{"all": "/a"}},
	})
	r = routeSet("/*all", "/a", "/:id")
	checkLookups(t, r, []lookupCase{
		{"/", "/*all", map[string]string{"all": "/"}},
		{"/a", "/a", map[string]string{}},
		{"/b", "/:id", map[string]string{"id": "b"}},
		{"/b/c", "/*all", map[string]string{"all": "/b/c"}},
	})

	s := New(Config{})
	s.GET("/*all", func(c *Context) error { return c.String(200, "[%s]", c.Param("all")) }).Async()
	s.POST("/x", noopHandler)
	for _, tc := range []struct {
		method, path string
		status       int
		body, allow  string
	}{
		{"GET", "/", 200, "[/]", ""},
		{"GET", "//", 200, "[/]", ""},
		{"HEAD", "/", 200, "", ""},
		{"OPTIONS", "/", 200, "", "GET, HEAD, OPTIONS"},
		{"POST", "/", 405, "405 Method Not Allowed", "GET, HEAD, OPTIONS"},
	} {
		got := serve421(t, s, tc.method, tc.path)
		if got.status != tc.status || (tc.method != "HEAD" && got.body != tc.body) || got.header("allow") != tc.allow {
			t.Errorf("%s %s = %d %q allow %q, want %d %q allow %q", tc.method, tc.path, got.status, got.body, got.header("allow"), tc.status, tc.body, tc.allow)
		}
	}
	a := &routerAdapter{server: s}
	if !a.RouteAsync("GET", "/") || !a.RouteAsync("HEAD", "/?x=1") {
		t.Error("RouteAsync does not see the async root catch-all at /")
	}
}

// findRootCatchAll is the out-of-line half of find's answer for "/": it
// appends the catch-all parameter only when the root has a catch-all child,
// and leaves params as they were when it has none.
func TestFindRootCatchAllContract(t *testing.T) {
	r := routeSet("/*all", "/a")
	root := r.trees[methodIndex("GET")]
	params := Params{{Key: "keep", Value: "1"}}
	handlers, fp, _ := findRootCatchAll(root, &params)
	if handlers == nil || fp != "/*all" {
		t.Fatalf("findRootCatchAll = %v %q, want the /*all route", handlers != nil, fp)
	}
	if len(params) != 2 || params[0] != (Param{Key: "keep", Value: "1"}) || params[1] != (Param{Key: "all", Value: "/"}) {
		t.Errorf("params = %v, want keep=1 then all=/", params)
	}

	for _, patterns := range [][]string{{"/a", "/:id"}, {"/a/*rest"}, {"/a"}} {
		r = routeSet(patterns...)
		root = r.trees[methodIndex("GET")]
		params = Params{{Key: "keep", Value: "1"}}
		if handlers, fp, async := findRootCatchAll(root, &params); handlers != nil || fp != "" || async || len(params) != 1 {
			t.Errorf("routes %v: findRootCatchAll = %v %q %v params %v, want no route and params unchanged", patterns, handlers != nil, fp, async, params)
		}
		if got, _ := lookup(r, "/"); got != "" {
			t.Errorf("routes %v: GET / reached %q, want no route", patterns, got)
		}
	}
}

// ---- from router_fuzz_test.go ----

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

// ---- from router_param_names_test.go ----

// One name for a parameter at one position (see the Routing section of the
// package documentation).

// mustPanic returns the text of the panic f raises, and fails when f does not.
func mustPanic(t *testing.T, f func()) (msg string) {
	t.Helper()
	defer func() {
		v := recover()
		if v == nil {
			t.Fatal("no panic")
		}
		msg, _ = v.(string)
	}()
	f()
	return ""
}

func TestParamNamesAtOnePositionAreRefused(t *testing.T) {
	for _, tc := range []struct{ first, second string }{
		{"/u/:id/:x", "/u/:name/static"},
		{"/u/:id", "/u/:name"},
		{"/u/:id", "/u/:name/b"},
		{"/u/:id/a", "/u/:name"},
		{"/a:x", "/a:y"},
		{"/v/:id/files/:a", "/v/:name/files/:b"},
		{"/:id/x", "/:name"},
	} {
		for _, order := range [][2]string{{tc.first, tc.second}, {tc.second, tc.first}} {
			r := newRouter()
			r.addRoute("GET", order[0], []HandlerFunc{noopHandler})
			msg := mustPanic(t, func() { r.addRoute("GET", order[1], []HandlerFunc{noopHandler}) })
			for _, want := range []string{"GET " + order[0], "GET " + order[1]} {
				if !strings.Contains(msg, want) {
					t.Errorf("%s then %s: panic %q does not name %q", order[0], order[1], msg, want)
				}
			}
		}
	}
}

func TestParamNamesThatAreNotConflicts(t *testing.T) {
	r := newRouter()
	for _, p := range []string{
		"/u/:id", "/u/:id/a", "/u/:id/:x", "/u/:id/:x/c", // one name at each position
		"/v/:name", // another prefix
		"/ab:x",    // follows other text than "/a:y" does
		"/a:y",     //
		"/w/:p/z",  // a parameter and a catch-all at one position
		"/w/*rest", //
		"/t/:name", // the catch-all name may equal a parameter name
		"/t/*name", //
		"/s/settings", "/s/search", "/s/:id", "/s/*rest",
	} {
		r.addRoute("GET", p, []HandlerFunc{noopHandler})
	}
	// The same pattern under another method is a tree of its own.
	r.addRoute("POST", "/u/:name", []HandlerFunc{noopHandler})
	r.addRoute("POST", "/u/:name/x", []HandlerFunc{noopHandler})
	if got := len(r.walk()); got != 17 {
		t.Errorf("walk() lists %d routes, want 17", got)
	}
}

// With one name at the position, a static segment beats a parameter below it
// whichever route is registered first.
func TestStaticBeatsParameterBelowASharedParameter(t *testing.T) {
	for _, order := range [][]string{{"/u/:id/:x", "/u/:id/static"}, {"/u/:id/static", "/u/:id/:x"}} {
		r := routeSet(order...)
		checkLookups(t, r, []lookupCase{
			{"/u/1/static", "/u/:id/static", map[string]string{"id": "1"}},
			{"/u/1/other", "/u/:id/:x", map[string]string{"id": "1", "x": "other"}},
		})
	}
}

// A refused registration changes nothing: not the tree, not the route count,
// not the adaptive bookkeeping a server default of async keeps per path.
func TestRefusedParamNameLeavesTheRouterAsItWas(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.GET("/u/:id/:x", noopHandler)
	routes := len(s.Routes())
	count := s.router.asyncRouteCount
	adaptive := len(s.router.adaptiveRoutes)
	msg := mustPanic(t, func() { s.GET("/new/:q/:name/static", noopHandler); s.GET("/u/:name/static", noopHandler) })
	if !strings.Contains(msg, "GET /u/:name/static") || !strings.Contains(msg, "GET /u/:id/:x") {
		t.Errorf("panic %q does not name both routes", msg)
	}
	if got := len(s.Routes()); got != routes+1 {
		t.Errorf("Routes() lists %d, want %d (the route before the refused one registered)", got, routes+1)
	}
	if got := len(s.router.adaptiveRoutes); got != adaptive+1 {
		t.Errorf("adaptiveRoutes holds %d, want %d: the refused route left an entry", got, adaptive+1)
	}
	if s.router.asyncRouteCount != count+1 {
		t.Errorf("asyncRouteCount = %d, want %d", s.router.asyncRouteCount, count+1)
	}
	if _, ok := s.router.adaptiveRoutes["/u/:name/static"]; ok {
		t.Error("the refused route is in adaptiveRoutes")
	}
	checkLookups(t, s.router, []lookupCase{
		{"/u/1/2", "/u/:id/:x", map[string]string{"id": "1", "x": "2"}},
		{"/u/1/static", "/u/:id/:x", map[string]string{"id": "1", "x": "static"}},
	})
}

func TestParamNameConflictThroughServerGroupAndAny(t *testing.T) {
	s := New(Config{})
	s.GET("/u/:id", noopHandler)
	g := s.Group("/u/")
	if msg := mustPanic(t, func() { g.GET("/:name", noopHandler) }); !strings.Contains(msg, "GET /u/:name") || !strings.Contains(msg, "GET /u/:id") {
		t.Errorf("group: panic %q does not name both routes", msg)
	}
	if msg := mustPanic(t, func() { s.Handle("GET", "/u/:other/x", noopHandler) }); !strings.Contains(msg, "/u/:other/x") {
		t.Errorf("Handle: panic %q", msg)
	}
	// Any registers every method: the methods that have no route there take
	// the name, and GET, which has one, refuses it.
	mustPanic(t, func() { s.Any("/u/:name", noopHandler) })
	g.GET("/:id/more", noopHandler)
}

// ---- from router_refusals_test.go ----

// A pattern that no request can reach, or that the tree cannot hold, is refused
// at registration with a panic that names the pattern and says why: a repeated
// slash (a request path is collapsed before the lookup), and a catch-all that
// is not a whole last segment (see the Routing section of the package
// documentation).

func TestRepeatedSlashInAPatternIsRefused(t *testing.T) {
	for _, p := range []string{"//", "/h//x", "/k//:id", "//a", "/a//", "/files//*rest", "/a///b"} {
		msg := mustPanic(t, func() { newRouter().addRoute("GET", p, []HandlerFunc{noopHandler}) })
		if !strings.Contains(msg, `"`+p+`"`) || !strings.Contains(msg, "repeated slash") {
			t.Errorf("%s: panic %q does not name the pattern and the reason", p, msg)
		}
	}
	// Through a server and groups, whichever side holds the slashes.
	s := New(Config{})
	for name, f := range map[string]func(){
		"server":       func() { s.GET("/h//x", noopHandler) },
		"group prefix": func() { s.Group("/h//").GET("/x", noopHandler) },
		"group path":   func() { s.Group("/h/").GET("//x", noopHandler) },
		"subgroup":     func() { s.Group("/h/").Group("//v").GET("/x", noopHandler) },
		"static":       func() { s.Static("/a//b", ".") },
		"handle":       func() { s.Handle("PROPFIND", "/d//x", noopHandler) },
	} {
		if msg := mustPanic(t, f); !strings.Contains(msg, "repeated slash") {
			t.Errorf("%s: panic %q", name, msg)
		}
	}
	if got := len(s.Routes()); got != 0 {
		t.Errorf("%d routes registered by refused calls", got)
	}
	// One slash, a trailing slash and the join of a prefix that ends in "/" are
	// not repeated slashes.
	s.Group("/h/").GET("/x", noopHandler)
	s.Group("/k/").GET("/", noopHandler)
	s.Group("/").GET("/y", noopHandler)
	if got := len(s.Routes()); got != 3 {
		t.Errorf("Routes() lists %d, want 3", got)
	}
}

func TestCatchAllInsideASegmentIsRefused(t *testing.T) {
	for _, p := range []string{"/m/x*mid", "/ab*rest", "/a/b*", "/a/:id*rest", "/a:x*y", "/x*"} {
		msg := mustPanic(t, func() { newRouter().addRoute("GET", p, []HandlerFunc{noopHandler}) })
		if !strings.Contains(msg, p) || !strings.Contains(msg, "whole") && !strings.Contains(msg, "empty") {
			t.Errorf("%s: panic %q does not name the pattern and the reason", p, msg)
		}
	}
	for _, p := range []string{"/m/x*mid", "/:a*b"} {
		msg := mustPanic(t, func() { New(Config{}).GET(p, noopHandler) })
		if !strings.Contains(msg, `"`+p+`"`) || !strings.Contains(msg, "whole last segment") {
			t.Errorf("%s: panic %q", p, msg)
		}
	}
	// A catch-all that is a whole last segment is as before.
	r := routeSet("/*all", "/f/*rest", "/f/:id/*rest")
	if got := len(r.walk()); got != 3 {
		t.Errorf("walk() lists %d routes, want 3", got)
	}
}

// Any validates every method before it registers the first, so a refused
// pattern leaves nothing behind: not the methods before the conflicting one,
// not an adaptive entry.
func TestAnyRefusesBeforeRegisteringAnyMethod(t *testing.T) {
	s := New(Config{AsyncHandlers: true})
	s.Handle("PUT", "/u/:id", noopHandler)
	g := s.Group("/g")
	g.Handle("DELETE", "/v/:id", noopHandler)
	before := slices.Clone(s.Routes())
	count := s.router.asyncRouteCount

	for name, f := range map[string]func(){
		"server any, name conflict at PUT":   func() { s.Any("/u/:name", noopHandler) },
		"group any, name conflict at DELETE": func() { g.Any("/v/:name", noopHandler) },
		"server any, repeated slash":         func() { s.Any("/a//b", noopHandler) },
		"group any, catch-all in a segment":  func() { g.Any("/a*b", noopHandler) },
	} {
		msg := mustPanic(t, f)
		if name == "server any, name conflict at PUT" && (!strings.Contains(msg, "PUT /u/:name") || !strings.Contains(msg, "PUT /u/:id")) {
			t.Errorf("%s: panic %q does not name both routes", name, msg)
		}
		if got := s.Routes(); !slices.Equal(got, before) {
			t.Errorf("%s: Routes() = %v, want %v (nothing registered)", name, got, before)
		}
		if s.router.asyncRouteCount != count || len(s.router.adaptiveRoutes) != 2 {
			t.Errorf("%s: async count %d, adaptive entries %d: the refused call left state behind", name, s.router.asyncRouteCount, len(s.router.adaptiveRoutes))
		}
	}
	// A pattern every method accepts still registers all seven.
	if got := len(s.Any("/ok/:id", noopHandler)); got != 7 {
		t.Errorf("Any registered %d routes, want 7", got)
	}
}

// ---- from router_search_firstbyte_test.go ----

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

// ---- from router_shape_random_test.go ----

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

// ---- from router_sibling_split_test.go ----

// A sibling registered after a route shares a prefix with it splits the node
// that holds the route. The route keeps its dispatch mode and a *Route kept
// from before the split still reaches its handlers.

// recorder returns a handler that appends tag to *log when run, so a test can
// read the order of a chain without a Context.
func recorder(log *[]string, tag string) HandlerFunc {
	return func(_ *Context) error {
		*log = append(*log, tag)
		return nil
	}
}

// runChain finds method+path and runs the chain it finds with a nil Context.
func runChain(t *testing.T, r *router, method, path string) {
	t.Helper()
	var params Params
	handlers, _, _ := r.find(method, path, &params)
	if handlers == nil {
		t.Fatalf("%s %s: no route", method, path)
	}
	for _, h := range handlers {
		if err := h(nil); err != nil {
			t.Fatal(err)
		}
	}
}

func TestSiblingRegistrationKeepsAsync(t *testing.T) {
	for _, tc := range []struct{ marked, sibling string }{
		{"/u/:id/profile", "/u/:id/projects"},
		{"/u/:id/profile", "/u/:id/pro"},
		{"/u/:id/profile", "/u/:id/p"},
		{"/u/:id/:x/profile", "/u/:id/:x/projects"},
		{"/profile", "/projects"},
		{"/profile", "/pr"},
		{"/files/*fp", "/fi"},
	} {
		t.Run(tc.marked+" then "+tc.sibling, func(t *testing.T) {
			s := New(Config{})
			s.GET(tc.marked, noopHandler).Async()
			s.GET(tc.sibling, noopHandler)
			if got := s.router.asyncRouteCount; got != 1 {
				t.Errorf("asyncRouteCount = %d, want 1", got)
			}
			fill := strings.NewReplacer(":id", "1", ":x", "2", "*fp", "a/b")
			if p := fill.Replace(tc.marked); !s.router.routeAsync("GET", p) {
				t.Errorf("routeAsync(%q) = false after a sibling was registered, want true", p)
			}
			if p := fill.Replace(tc.sibling); s.router.routeAsync("GET", p) {
				t.Errorf("routeAsync(%q) = true, the sibling was not marked", p)
			}
		})
	}
}

// The flag is read from the node the tree search reaches, not from the static
// map, so check it there as well: a fully static route has both.
func TestSiblingRegistrationKeepsAsyncInTree(t *testing.T) {
	s := New(Config{})
	s.GET("/profile", noopHandler).Async()
	s.GET("/projects", noopHandler)
	var params Params
	handlers, _, async := search(s.router.trees[mGET], "profile", &params)
	if handlers == nil || !async {
		t.Fatalf("search(profile): handlers=%v async=%v, want a route with async true", handlers != nil, async)
	}
	handlers, _, async = search(s.router.trees[mGET], "projects", &params)
	if handlers == nil || async {
		t.Fatalf("search(projects): handlers=%v async=%v, want a route with async false", handlers != nil, async)
	}
}

func TestSiblingAfterAsyncThroughAdapter(t *testing.T) {
	s := New(Config{})
	s.GET("/u/:id/profile", noopHandler).Async()
	s.GET("/u/:id/projects", noopHandler)
	s.GET("/quick", noopHandler)
	a := &routerAdapter{server: s}
	for target, want := range map[string]bool{
		"/u/1/profile":          true,
		"/u/1/profile?x=1":      true,
		"/u/1/projects":         false,
		"/u/1/projects?x=/u/1/": false,
		"/quick":                false,
	} {
		if got := a.RouteAsync("GET", target); got != want {
			t.Errorf("RouteAsync(%q) = %v, want %v", target, got, want)
		}
	}
}

// Async called on the kept *Route after a sibling exists takes effect.
func TestRouteAsyncAfterSibling(t *testing.T) {
	for _, path := range []string{"/u/:id/profile", "/profile"} {
		t.Run(path, func(t *testing.T) {
			s := New(Config{})
			r := s.GET(path, noopHandler)
			s.GET(strings.TrimSuffix(path, "file")+"jects", noopHandler)
			if s.router.hasAsyncRoutes() {
				t.Fatal("no route is async yet")
			}
			r.Async()
			if !s.router.hasAsyncRoutes() {
				t.Error("Async on the kept route did not count an async route")
			}
			concrete := strings.ReplaceAll(path, ":id", "1")
			if !s.router.routeAsync("GET", concrete) {
				t.Errorf("routeAsync(%q) = false after Async, want true", concrete)
			}
			r.Sync()
			if s.router.routeAsync("GET", concrete) {
				t.Errorf("routeAsync(%q) = true after Sync, want false", concrete)
			}
			if s.router.hasAsyncRoutes() {
				t.Error("Sync on the kept route left an async route counted")
			}
		})
	}
}

// A group marked Async, then one route opted out with Sync after a sibling.
func TestRouteSyncAfterSiblingInAsyncGroup(t *testing.T) {
	s := New(Config{})
	g := s.Group("/api").Async()
	r := g.GET("/users/:id/profile", noopHandler)
	g.GET("/users/:id/projects", noopHandler)
	if !s.router.routeAsync("GET", "/api/users/1/profile") {
		t.Fatal("the group's mode is lost by the sibling")
	}
	r.Sync()
	if s.router.routeAsync("GET", "/api/users/1/profile") {
		t.Error("Sync on the kept route did not take effect")
	}
	if !s.router.routeAsync("GET", "/api/users/1/projects") {
		t.Error("Sync on one route changed its sibling")
	}
}

// useOrFail calls r.Use and reports a panic as a test failure, so the cases
// after it still run.
func useOrFail(t *testing.T, r *Route, mw ...HandlerFunc) {
	t.Helper()
	defer func() {
		if p := recover(); p != nil {
			t.Fatalf("Use on the kept route panicked: %v", p)
		}
	}()
	r.Use(mw...)
}

// Use on a *Route kept across a sibling registration.
func TestRouteUseAfterSibling(t *testing.T) {
	for _, tc := range []struct {
		path, sibling, request string
	}{
		{"/profile", "/projects", "/profile"},
		{"/u/:id/profile", "/u/:id/projects", "/u/1/profile"},
		{"/pr", "/profile", "/pr"},
		{"/files/*fp", "/fi", "/files/a"},
	} {
		t.Run(tc.path+" then "+tc.sibling, func(t *testing.T) {
			var log []string
			s := New(Config{})
			r := s.GET(tc.path, recorder(&log, "handler"))
			s.GET(tc.sibling, recorder(&log, "sibling"))
			useOrFail(t, r, recorder(&log, "mw1"), recorder(&log, "mw2"))
			runChain(t, s.router, "GET", tc.request)
			if want := []string{"mw1", "mw2", "handler"}; !slices.Equal(log, want) {
				t.Errorf("chain ran %v, want %v", log, want)
			}
		})
	}
}

// The static fast-path map and the tree must agree after Use on a kept route.
func TestRouteUseAfterSiblingKeepsStaticMapInSync(t *testing.T) {
	var log []string
	s := New(Config{})
	r := s.GET("/profile", recorder(&log, "handler"))
	s.GET("/projects", noopHandler)
	useOrFail(t, r, recorder(&log, "mw"))
	r.Async()
	e := s.router.staticRoutes[mGET]["/profile"]
	if len(e.handlers) != 2 || !e.async {
		t.Fatalf("static entry = %d handlers, async %v, want 2 and true", len(e.handlers), e.async)
	}
	var params Params
	handlers, _, async := search(s.router.trees[mGET], "profile", &params)
	if len(handlers) != 2 || !async {
		t.Fatalf("tree entry = %d handlers, async %v, want 2 and true", len(handlers), async)
	}
}

// Name on a kept route still registers the name and URL resolves it.
func TestRouteNameAfterSibling(t *testing.T) {
	s := New(Config{})
	r := s.GET("/u/:id/profile", noopHandler)
	s.GET("/u/:id/projects", noopHandler)
	r.Name("profile")
	if got, err := s.URL("profile", "7"); err != nil || got != "/u/7/profile" {
		t.Errorf("URL(profile, 7) = %q, %v", got, err)
	}
	if err := s.GET("/u/:id/pro", noopHandler).TryName("profile"); err == nil {
		t.Error("a second route named profile was accepted")
	}
}

// A chain of splits: the first *Route survives every later split of its node.
func TestRouteSurvivesRepeatedSplits(t *testing.T) {
	var log []string
	s := New(Config{})
	r := s.GET("/abcdef", recorder(&log, "handler"))
	for _, p := range []string{"/abcxyz", "/abq", "/a", "/abcdefg", "/abcde", "/ab", "/abc"} {
		s.GET(p, noopHandler)
	}
	useOrFail(t, r, recorder(&log, "mw"))
	r.Async()
	runChain(t, s.router, "GET", "/abcdef")
	if want := []string{"mw", "handler"}; !slices.Equal(log, want) {
		t.Errorf("chain ran %v, want %v", log, want)
	}
	if !s.router.routeAsync("GET", "/abcdef") {
		t.Error("routeAsync(/abcdef) = false")
	}
	for _, p := range []string{"/abcxyz", "/abq", "/a", "/abcdefg", "/abcde", "/ab", "/abc"} {
		if s.router.routeAsync("GET", p) {
			t.Errorf("routeAsync(%q) = true, only /abcdef was marked", p)
		}
	}
}

// Every route is still listed once after splits, in the same order.
func TestSplitKeepsWalkOrder(t *testing.T) {
	s := New(Config{})
	for _, p := range []string{"/settings", "/search", "/:id", "/se", "/s", "/*rest"} {
		s.GET(p, noopHandler)
	}
	var got []string
	for _, ri := range s.Routes() {
		got = append(got, ri.Path)
	}
	want := []string{"/s", "/se", "/settings", "/search", "/:id", "/*rest"}
	if !slices.Equal(got, want) {
		t.Errorf("Routes() = %v, want %v", got, want)
	}
}

// Route.Use puts its middleware after the server, group and earlier Use
// middleware and before the handler (the godoc of Route.Use says so).
func TestRouteUseChainOrderWithGroupAndRepeatedUse(t *testing.T) {
	var log []string
	s := New(Config{})
	s.Use(recorder(&log, "server"))
	g := s.Group("/g", recorder(&log, "group"))
	r := g.GET("/x", recorder(&log, "handler"))
	r.Use(recorder(&log, "use1"))
	r.Use(recorder(&log, "use2"), recorder(&log, "use3"))
	runChain(t, s.router, "GET", "/g/x")
	want := []string{"server", "group", "use1", "use2", "use3", "handler"}
	if !slices.Equal(log, want) {
		t.Errorf("chain ran %v, want %v", log, want)
	}
}

// ---- from router_slashes_test.go ----

// Repeated slashes collapse first and a trailing slash is never removed (see the
// Routing section of the package documentation).

// Repeated slashes collapse first and a trailing slash is never removed.
func TestCleanPathKeepsTheTrailingSlash(t *testing.T) {
	for in, want := range map[string]string{
		"/":              "/",
		"//":             "/",
		"///":            "/",
		"/a":             "/a",
		"/a/":            "/a/",
		"/a//":           "/a/",
		"//a//":          "/a/",
		"//files//":      "/files/",
		"/users/42//":    "/users/42/",
		"/a//b///c":      "/a/b/c",
		"/a//b///c//":    "/a/b/c/",
		"/users//42/":    "/users/42/",
		"/users/42":      "/users/42",
		"":               "/",
		"/a/b/":          "/a/b/",
		"/%2F//x":        "/%2F/x",
		"//x/y//z/w///":  "/x/y/z/w/",
		"/api/v1///":     "/api/v1/",
		"/a/./b//":       "/a/./b/",
		"//////a//////":  "/a/",
		"/users/:id//":   "/users/:id/",
		"/files///a/b//": "/files/a/b/",
	} {
		if got := cleanPath(in); got != want {
			t.Errorf("cleanPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestTrailingSlashIsNeverStripped(t *testing.T) {
	r := routeSet("/users/:id", "/files/*rest", "/docs", "/slash/", "/both", "/both/")
	checkLookups(t, r, []lookupCase{
		{"/users/42", "/users/:id", map[string]string{"id": "42"}},
		{"//users//42", "/users/:id", map[string]string{"id": "42"}},
		{"/users/42/", "", nil},
		{"/users/42//", "", nil},
		{"//users//42//", "", nil},
		{"/docs", "/docs", map[string]string{}},
		{"/docs/", "", nil},
		{"/docs//", "", nil},
		{"/slash/", "/slash/", map[string]string{}},
		{"//slash//", "/slash/", map[string]string{}},
		{"/slash", "", nil},
		{"/both", "/both", map[string]string{}},
		{"/both/", "/both/", map[string]string{}},
		{"/both//", "/both/", map[string]string{}},
		{"//both//", "/both/", map[string]string{}},
		// The catch-all takes a trailing slash as part of its value.
		{"/files/", "/files/*rest", map[string]string{"rest": "/"}},
		{"//files//", "/files/*rest", map[string]string{"rest": "/"}},
		{"/files/a//", "/files/*rest", map[string]string{"rest": "/a/"}},
		{"/files", "", nil},
	})
}

// Through a server: the 404, the Allow list of a 405 and of the automatic
// OPTIONS answer, and HEAD all see the cleaned path, with its trailing slash.
func TestTrailingSlashThroughServerHEADOPTIONSAndAllow(t *testing.T) {
	s := New(Config{})
	s.GET("/users/:id", func(c *Context) error { return c.String(200, "user %s", c.Param("id")) })
	s.POST("/items/", func(c *Context) error { return c.String(201, "made") })
	s.GET("/async/:id", noopHandler).Async()

	for _, tc := range []struct {
		method, path string
		status       int
		allow        string
	}{
		{"GET", "/users/42", 200, ""},
		{"GET", "//users//42", 200, ""},
		{"HEAD", "//users//42", 200, ""},
		{"OPTIONS", "//users//42", 200, "GET, HEAD, OPTIONS"},
		{"GET", "/users/42/", 404, ""},
		{"GET", "/users/42//", 404, ""},
		{"HEAD", "/users/42//", 404, ""},
		{"OPTIONS", "/users/42//", 404, ""},
		{"POST", "/users/42//", 404, ""},
		{"POST", "/items/", 201, ""},
		{"POST", "/items//", 201, ""},
		{"POST", "/items", 404, ""},
		{"GET", "/items//", 405, "POST, OPTIONS"},
		{"OPTIONS", "/items//", 200, "POST, OPTIONS"},
		{"OPTIONS", "/items", 404, ""},
	} {
		r := serve421(t, s, tc.method, tc.path)
		if r.status != tc.status || r.header("allow") != tc.allow {
			t.Errorf("%s %s = %d, allow %q; want %d, %q", tc.method, tc.path, r.status, r.header("allow"), tc.status, tc.allow)
		}
	}

	a := &routerAdapter{server: s}
	for _, tc := range []struct {
		target string
		want   bool
	}{
		{"/async/1", true},
		{"/async/1?x=1", true},
		{"//async//1?x=//", true},
		{"/async/1/", false},
		{"/async/1//?x=1", false},
	} {
		if got := a.RouteAsync("GET", tc.target); got != tc.want {
			t.Errorf("RouteAsync(GET %s) = %v, want %v", tc.target, got, tc.want)
		}
	}
	if got := s.router.allowedMethods("/users/42//", ""); got != nil {
		t.Errorf("Allow for /users/42// = %v, want none", got)
	}
	if got := s.router.allowedMethods("/items//", ""); !slices.Equal(got, []string{"POST", "OPTIONS"}) {
		t.Errorf("Allow for /items// = %v, want POST, OPTIONS", got)
	}
}

// ---- from router_test.go ----

func TestRouterStaticRoutes(t *testing.T) {
	r := newRouter()
	called := ""
	r.addRoute("GET", "/", []HandlerFunc{func(_ *Context) error { called = "/"; return nil }})
	r.addRoute("GET", "/hello", []HandlerFunc{func(_ *Context) error { called = "/hello"; return nil }})
	r.addRoute("GET", "/hello/world", []HandlerFunc{func(_ *Context) error { called = "/hello/world"; return nil }})

	var params Params

	handlers, fp, _ := r.find("GET", "/", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /")
	}
	_ = handlers[0](nil)
	if called != "/" {
		t.Fatalf("expected /, got %s", called)
	}
	if fp != "/" {
		t.Fatalf("expected fullPath /, got %s", fp)
	}

	params = params[:0]
	handlers, fp, _ = r.find("GET", "/hello", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /hello")
	}
	_ = handlers[0](nil)
	if called != "/hello" {
		t.Fatalf("expected /hello, got %s", called)
	}
	if fp != "/hello" {
		t.Fatalf("expected fullPath /hello, got %s", fp)
	}

	params = params[:0]
	handlers, fp, _ = r.find("GET", "/hello/world", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /hello/world")
	}
	_ = handlers[0](nil)
	if called != "/hello/world" {
		t.Fatalf("expected /hello/world, got %s", called)
	}
	if fp != "/hello/world" {
		t.Fatalf("expected fullPath /hello/world, got %s", fp)
	}
}

func TestRouterParamRoutes(t *testing.T) {
	r := newRouter()
	r.addRoute("GET", "/users/:id", []HandlerFunc{func(_ *Context) error { return nil }})
	r.addRoute("GET", "/users/:id/posts/:pid", []HandlerFunc{func(_ *Context) error { return nil }})

	var params Params

	handlers, fp, _ := r.find("GET", "/users/42", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /users/42")
	}
	if len(params) != 1 || params[0].Key != "id" || params[0].Value != "42" {
		t.Fatalf("expected id=42, got %+v", params)
	}
	if fp != "/users/:id" {
		t.Fatalf("expected fullPath /users/:id, got %s", fp)
	}

	params = params[:0]
	handlers, fp, _ = r.find("GET", "/users/7/posts/99", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /users/7/posts/99")
	}
	if len(params) != 2 {
		t.Fatalf("expected 2 params, got %d: %+v", len(params), params)
	}
	if params[0].Key != "id" || params[0].Value != "7" {
		t.Fatalf("expected id=7, got %+v", params[0])
	}
	if params[1].Key != "pid" || params[1].Value != "99" {
		t.Fatalf("expected pid=99, got %+v", params[1])
	}
	if fp != "/users/:id/posts/:pid" {
		t.Fatalf("expected fullPath /users/:id/posts/:pid, got %s", fp)
	}
}

func TestRouterCatchAll(t *testing.T) {
	r := newRouter()
	r.addRoute("GET", "/files/*filepath", []HandlerFunc{func(_ *Context) error { return nil }})

	var params Params
	handlers, fp, _ := r.find("GET", "/files/css/style.css", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /files/css/style.css")
	}
	if len(params) != 1 || params[0].Key != "filepath" {
		t.Fatalf("expected filepath param, got %+v", params)
	}
	if fp != "/files/*filepath" {
		t.Fatalf("expected fullPath /files/*filepath, got %s", fp)
	}
}

func TestRouterNotFound(t *testing.T) {
	r := newRouter()
	r.addRoute("GET", "/hello", []HandlerFunc{func(_ *Context) error { return nil }})

	var params Params
	handlers, _, _ := r.find("GET", "/notfound", &params)
	if handlers != nil {
		t.Fatal("expected nil handlers for /notfound")
	}

	handlers, _, _ = r.find("POST", "/hello", &params)
	if handlers != nil {
		t.Fatal("expected nil handlers for POST /hello")
	}
}

func TestRouterMethodSeparation(t *testing.T) {
	r := newRouter()
	getCalled := false
	postCalled := false
	r.addRoute("GET", "/test", []HandlerFunc{func(_ *Context) error { getCalled = true; return nil }})
	r.addRoute("POST", "/test", []HandlerFunc{func(_ *Context) error { postCalled = true; return nil }})

	var params Params
	handlers, _, _ := r.find("GET", "/test", &params)
	if handlers == nil {
		t.Fatal("expected GET handler")
	}
	_ = handlers[0](nil)
	if !getCalled {
		t.Fatal("GET handler not called")
	}

	handlers, _, _ = r.find("POST", "/test", &params)
	if handlers == nil {
		t.Fatal("expected POST handler")
	}
	_ = handlers[0](nil)
	if !postCalled {
		t.Fatal("POST handler not called")
	}
}

func TestRouterAllowedMethods(t *testing.T) {
	r := newRouter()
	r.addRoute("GET", "/resource", []HandlerFunc{func(_ *Context) error { return nil }})
	r.addRoute("POST", "/resource", []HandlerFunc{func(_ *Context) error { return nil }})
	r.addRoute("PUT", "/resource", []HandlerFunc{func(_ *Context) error { return nil }})

	// celeris#421: HEAD (answered by the GET route) and OPTIONS (answered
	// automatically) are allowed too.
	allowed := r.allowedMethods("/resource", "DELETE")
	if got := strings.Join(allowed, ", "); got != "GET, POST, PUT, HEAD, OPTIONS" {
		t.Fatalf("allowed %q, want %q", got, "GET, POST, PUT, HEAD, OPTIONS")
	}

	// Exclude GET — should return POST, PUT, HEAD, OPTIONS.
	allowed = r.allowedMethods("/resource", "GET")
	if got := strings.Join(allowed, ", "); got != "POST, PUT, HEAD, OPTIONS" {
		t.Fatalf("allowed %q, want %q", got, "POST, PUT, HEAD, OPTIONS")
	}

	// Unknown path — no methods.
	allowed = r.allowedMethods("/missing", "GET")
	if len(allowed) != 0 {
		t.Fatalf("expected 0 allowed methods, got %d: %v", len(allowed), allowed)
	}
}

func TestRouterOverlappingPaths(t *testing.T) {
	r := newRouter()
	r.addRoute("GET", "/api/users", []HandlerFunc{func(_ *Context) error { return nil }})
	r.addRoute("GET", "/api/users/:id", []HandlerFunc{func(_ *Context) error { return nil }})
	r.addRoute("GET", "/api/posts", []HandlerFunc{func(_ *Context) error { return nil }})

	var params Params

	handlers, _, _ := r.find("GET", "/api/users", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /api/users")
	}

	params = params[:0]
	handlers, _, _ = r.find("GET", "/api/users/123", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /api/users/123")
	}
	if len(params) != 1 || params[0].Value != "123" {
		t.Fatalf("expected id=123, got %+v", params)
	}

	params = params[:0]
	handlers, _, _ = r.find("GET", "/api/posts", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /api/posts")
	}
}

func TestRouterFullPath(t *testing.T) {
	r := newRouter()
	r.addRoute("GET", "/", []HandlerFunc{func(_ *Context) error { return nil }})
	r.addRoute("GET", "/users/:id", []HandlerFunc{func(_ *Context) error { return nil }})
	r.addRoute("GET", "/files/*path", []HandlerFunc{func(_ *Context) error { return nil }})
	r.addRoute("GET", "/static/about", []HandlerFunc{func(_ *Context) error { return nil }})

	tests := []struct {
		path    string
		wantFP  string
		wantNil bool
	}{
		{"/", "/", false},
		{"/users/42", "/users/:id", false},
		{"/files/a/b/c", "/files/*path", false},
		{"/static/about", "/static/about", false},
		{"/missing", "", true},
	}

	for _, tt := range tests {
		var params Params
		handlers, fp, _ := r.find("GET", tt.path, &params)
		if tt.wantNil {
			if handlers != nil {
				t.Fatalf("path %s: expected nil handlers", tt.path)
			}
			continue
		}
		if handlers == nil {
			t.Fatalf("path %s: expected handlers", tt.path)
		}
		if fp != tt.wantFP {
			t.Fatalf("path %s: expected fullPath %q, got %q", tt.path, tt.wantFP, fp)
		}
	}
}

func TestRouteName(t *testing.T) {
	r := newRouter()
	route := r.addRoute("GET", "/users/:id", []HandlerFunc{func(_ *Context) error { return nil }})
	named := route.Name("user-by-id")
	if named != route {
		t.Fatal("expected Name to return same Route")
	}
	if route.name != "user-by-id" {
		t.Fatalf("expected name 'user-by-id', got %q", route.name)
	}
}

func TestRouterStaticPriorityOverParam(t *testing.T) {
	r := newRouter()
	paramCalled := false
	staticCalled := false
	// Register param BEFORE static — static must still win.
	r.addRoute("GET", "/users/:id", []HandlerFunc{func(_ *Context) error { paramCalled = true; return nil }})
	r.addRoute("GET", "/users/new", []HandlerFunc{func(_ *Context) error { staticCalled = true; return nil }})

	var params Params

	// /users/new should match the static route.
	handlers, _, _ := r.find("GET", "/users/new", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /users/new")
	}
	_ = handlers[0](nil)
	if !staticCalled {
		t.Fatal("expected static handler to be called for /users/new")
	}
	if paramCalled {
		t.Fatal("param handler should not be called for /users/new")
	}

	// /users/42 should still match the param route.
	paramCalled = false
	staticCalled = false
	params = params[:0]
	handlers, _, _ = r.find("GET", "/users/42", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /users/42")
	}
	_ = handlers[0](nil)
	if !paramCalled {
		t.Fatal("expected param handler to be called for /users/42")
	}
	if len(params) != 1 || params[0].Value != "42" {
		t.Fatalf("expected id=42, got %+v", params)
	}
}

func TestCatchAllDedup(t *testing.T) {
	r := newRouter()
	h1 := []HandlerFunc{func(_ *Context) error { return nil }}
	h2 := []HandlerFunc{func(_ *Context) error { return nil }}

	r.addRoute("GET", "/files/*filepath", h1)
	r.addRoute("GET", "/files/*path", h2)

	var params Params
	handlers, _, _ := r.find("GET", "/files/a.txt", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /files/a.txt")
	}
	// Both registrations share the same catchall node. The second replaces the
	// handler, so its name ("path") is the one the handler reads.
	if len(params) != 1 || params[0].Key != "path" {
		t.Fatalf("expected param key 'path', got %+v", params)
	}
}

func TestTrailingSlashSeparateRoutes(t *testing.T) {
	r := newRouter()
	withSlash := false
	withoutSlash := false
	r.addRoute("GET", "/users", []HandlerFunc{func(_ *Context) error { withoutSlash = true; return nil }})
	r.addRoute("GET", "/users/", []HandlerFunc{func(_ *Context) error { withSlash = true; return nil }})

	var params Params

	handlers, _, _ := r.find("GET", "/users", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /users")
	}
	_ = handlers[0](nil)
	if !withoutSlash {
		t.Fatal("expected /users handler")
	}

	handlers, _, _ = r.find("GET", "/users/", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /users/")
	}
	_ = handlers[0](nil)
	if !withSlash {
		t.Fatal("expected /users/ handler")
	}
}

func TestParamAtRoot(t *testing.T) {
	r := newRouter()
	r.addRoute("GET", "/:id", []HandlerFunc{func(_ *Context) error { return nil }})

	var params Params
	handlers, fp, _ := r.find("GET", "/42", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /42")
	}
	if len(params) != 1 || params[0].Key != "id" || params[0].Value != "42" {
		t.Fatalf("expected id=42, got %+v", params)
	}
	if fp != "/:id" {
		t.Fatalf("expected fullPath /:id, got %s", fp)
	}
}

func TestCatchAllAtRoot(t *testing.T) {
	r := newRouter()
	r.addRoute("GET", "/*filepath", []HandlerFunc{func(_ *Context) error { return nil }})

	var params Params
	handlers, fp, _ := r.find("GET", "/a/b/c", &params)
	if handlers == nil {
		t.Fatal("expected handlers for /a/b/c")
	}
	if len(params) != 1 || params[0].Key != "filepath" {
		t.Fatalf("expected filepath param, got %+v", params)
	}
	if fp != "/*filepath" {
		t.Fatalf("expected fullPath /*filepath, got %s", fp)
	}
}

func TestParamsGet(t *testing.T) {
	params := Params{
		{Key: "id", Value: "42"},
		{Key: "name", Value: "alice"},
	}

	// Found case.
	v, ok := params.Get("id")
	if !ok || v != "42" {
		t.Fatalf("expected (42, true), got (%s, %v)", v, ok)
	}

	v, ok = params.Get("name")
	if !ok || v != "alice" {
		t.Fatalf("expected (alice, true), got (%s, %v)", v, ok)
	}

	// Not-found case.
	v, ok = params.Get("missing")
	if ok || v != "" {
		t.Fatalf("expected ('', false), got (%s, %v)", v, ok)
	}
}
