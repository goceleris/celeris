package celeris

import (
	"slices"
	"testing"
)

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
