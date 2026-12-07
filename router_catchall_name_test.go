package celeris

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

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
	if handlers, _, _ = r.find("GET", "/f/", &params); handlers == nil || len(params) != 1 || params[0] != (Param{Key: "b", Value: ""}) {
		t.Errorf("GET /f/ params = %v, want b empty", params)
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

// Two parameters at one position with different names are two routes today:
// they are tried in registration order and the first that can answer wins, so
// the second name is reached only by a request the first cannot answer. This
// test records that behaviour; it does not assert it is right.
func TestParamSiblingsWithDifferentNamesAreTriedInOrder(t *testing.T) {
	warnings := captureWarnings(t)
	r := newRouter()
	r.addRoute("GET", "/u/:id", []HandlerFunc{noopHandler})
	r.addRoute("GET", "/u/:name", []HandlerFunc{noopHandler})
	r.addRoute("GET", "/u/:id/a", []HandlerFunc{noopHandler})
	r.addRoute("GET", "/u/:name/b", []HandlerFunc{noopHandler})
	checkLookups(t, r, []lookupCase{
		{"/u/1", "/u/:id", map[string]string{"id": "1"}},
		{"/u/1/a", "/u/:id/a", map[string]string{"id": "1"}},
		{"/u/1/b", "/u/:name/b", map[string]string{"name": "1"}},
	})
	if strings.Contains(warnings.String(), "duplicate") {
		t.Errorf("a duplicate warning was logged for differently named parameters: %q", warnings.String())
	}
	if routes := r.walk(); len(routes) != 4 {
		t.Errorf("walk() lists %d routes, want 4", len(routes))
	}
}
