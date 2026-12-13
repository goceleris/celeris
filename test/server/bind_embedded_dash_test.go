package celeris_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// A "-" tag on an embedded struct leaves every field behind it out of that
// source, as json:"-" does in encoding/json.

// DashFields has a key for every source, so each test can tell which sources
// reached it.
type DashFields struct {
	Role  string `param:"role" query:"role" header:"x-role" form:"role"`
	Level int    `param:"level" query:"level" header:"x-level" form:"level" default:"1"`
}

// dashFields is DashFields as an unexported type.
type dashFields struct {
	Role  string `param:"role" query:"role" header:"x-role" form:"role"`
	Level int    `param:"level" query:"level" header:"x-level" form:"level" default:"1"`
}

type DashNest struct {
	DashFields
}

type dashParam struct {
	DashFields `param:"-"`
}

type dashQuery struct {
	DashFields `query:"-"`
}

type dashHeader struct {
	DashFields `header:"-"`
}

type dashForm struct {
	DashFields `form:"-"`
}

// dashRequest is a context that supplies role and level in every source.
func dashRequest(t *testing.T) *celeris.Context {
	t.Helper()
	opts := append(formOpts("role=form&level=5"),
		celeristest.WithParam("role", "param"), celeristest.WithParam("level", "2"),
		celeristest.WithHeader("X-Role", "header"), celeristest.WithHeader("X-Level", "4"))
	ctx, _ := celeristest.NewContextT(t, "POST", "/x?role=query&level=3", opts...)
	return ctx
}

// An excluded source sets nothing, not even a default; every other source
// still binds the same fields.
func TestBindDashOnEmbeddedStruct(t *testing.T) {
	binders := []struct {
		source string
		bind   func(*celeris.Context, any) error
		want   DashFields
		target func() (any, *DashFields)
	}{
		{"param", (*celeris.Context).BindParams, DashFields{"param", 2}, func() (any, *DashFields) {
			v := &dashParam{}
			return v, &v.DashFields
		}},
		{"query", (*celeris.Context).BindQuery, DashFields{"query", 3}, func() (any, *DashFields) {
			v := &dashQuery{}
			return v, &v.DashFields
		}},
		{"header", (*celeris.Context).BindHeader, DashFields{"header", 4}, func() (any, *DashFields) {
			v := &dashHeader{}
			return v, &v.DashFields
		}},
		{"form", (*celeris.Context).BindForm, DashFields{"form", 5}, func() (any, *DashFields) {
			v := &dashForm{}
			return v, &v.DashFields
		}},
	}
	for _, excluded := range binders {
		t.Run(excluded.source, func(t *testing.T) {
			for _, b := range binders {
				v, got := excluded.target()
				if err := b.bind(dashRequest(t), v); err != nil {
					t.Fatalf("%s binder: %v", b.source, err)
				}
				want := b.want
				if b.source == excluded.source {
					want = DashFields{}
				}
				if *got != want {
					t.Errorf("%s binder on a struct embedded with %s:\"-\": got %+v, want %+v",
						b.source, excluded.source, *got, want)
				}
			}
		})
	}
}

// dashBinders are the four single-source binders and what each reads from
// dashRequest.
var dashBinders = []struct {
	source string
	bind   func(*celeris.Context, any) error
	want   DashFields
}{
	{"param", (*celeris.Context).BindParams, DashFields{"param", 2}},
	{"query", (*celeris.Context).BindQuery, DashFields{"query", 3}},
	{"header", (*celeris.Context).BindHeader, DashFields{"header", 4}},
	{"form", (*celeris.Context).BindForm, DashFields{"form", 5}},
}

const nilEmbedError = "cannot bind into the embedded pointer to unexported struct type"

// An embedded struct with no tag binds from every source: by value, by pointer
// (allocated for the value), and of an unexported type, by value or through a
// pointer the caller has set. A nil pointer to an unexported type cannot be
// set, and a request value for it is an error. None of this is changed by the
// "-" rule.
func TestBindUntaggedEmbeddedStructStillBinds(t *testing.T) {
	for _, b := range dashBinders {
		t.Run(b.source, func(t *testing.T) {
			bind := func(v any) {
				t.Helper()
				if err := b.bind(dashRequest(t), v); err != nil {
					t.Fatalf("%T: %v", v, err)
				}
			}

			var value struct{ DashFields }
			bind(&value)
			if value.DashFields != b.want {
				t.Errorf("by value: got %+v, want %+v", value.DashFields, b.want)
			}

			var pointer struct{ *DashFields }
			bind(&pointer)
			if pointer.DashFields == nil || *pointer.DashFields != b.want {
				t.Errorf("by pointer: got %+v, want %+v", pointer.DashFields, b.want)
			}

			var unexported struct{ dashFields }
			bind(&unexported)
			if unexported.dashFields != dashFields(b.want) {
				t.Errorf("unexported: got %+v, want %+v", unexported.dashFields, b.want)
			}

			set := struct{ *dashFields }{&dashFields{}}
			bind(&set)
			if *set.dashFields != dashFields(b.want) {
				t.Errorf("unexported pointer, set: got %+v, want %+v", *set.dashFields, b.want)
			}

			var unset struct{ *dashFields }
			err := b.bind(dashRequest(t), &unset)
			if err == nil || !strings.Contains(err.Error(), nilEmbedError) || unset.dashFields != nil {
				t.Errorf("unexported pointer, nil: err %v, pointer %v; want the error and nil", err, unset.dashFields)
			}
		})
	}
}

// The same shapes with a "-" for two of the sources: those two set nothing,
// allocate nothing and report nothing, and the other two bind as above.
func TestBindDashOnPointerAndUnexportedEmbeds(t *testing.T) {
	for _, b := range dashBinders {
		t.Run(b.source, func(t *testing.T) {
			excluded := b.source == "query" || b.source == "header"
			want := b.want
			if excluded {
				want = DashFields{}
			}
			bind := func(v any) {
				t.Helper()
				if err := b.bind(dashRequest(t), v); err != nil {
					t.Fatalf("%T: %v", v, err)
				}
			}

			var pointer struct {
				*DashFields `query:"-" header:"-"`
			}
			bind(&pointer)
			switch {
			case excluded && pointer.DashFields != nil:
				t.Errorf("by pointer: allocated %+v, want nil", *pointer.DashFields)
			case !excluded && (pointer.DashFields == nil || *pointer.DashFields != want):
				t.Errorf("by pointer: got %+v, want %+v", pointer.DashFields, want)
			}

			var unexported struct {
				dashFields `query:"-" header:"-"`
			}
			bind(&unexported)
			if unexported.dashFields != dashFields(want) {
				t.Errorf("unexported: got %+v, want %+v", unexported.dashFields, want)
			}

			var unset struct {
				*dashFields `query:"-" header:"-"`
			}
			err := b.bind(dashRequest(t), &unset)
			switch {
			case excluded && err != nil:
				t.Errorf("unexported pointer, nil, excluded: %v, want no error", err)
			case !excluded && (err == nil || !strings.Contains(err.Error(), nilEmbedError)):
				t.Errorf("unexported pointer, nil: err %v, want %q", err, nilEmbedError)
			}
			if unset.dashFields != nil {
				t.Errorf("unexported pointer, nil: now %+v", *unset.dashFields)
			}
		})
	}
}

// A request that names none of the keys: the default reaches an embedded
// struct with no tag, and not one the source is excluded from.
func TestBindDashOnEmbeddedStructDefaults(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x")
	var plain struct{ *DashFields }
	if err := ctx.BindQuery(&plain); err != nil {
		t.Fatal(err)
	}
	if plain.DashFields == nil || plain.Level != 1 {
		t.Errorf("untagged: got %+v, want the default Level 1", plain.DashFields)
	}
	var dashed struct {
		*DashFields `query:"-"`
	}
	if err := ctx.BindQuery(&dashed); err != nil {
		t.Fatal(err)
	}
	if dashed.DashFields != nil {
		t.Errorf("excluded: allocated %+v, want nil", *dashed.DashFields)
	}
}

// BindAll applies the same rule source by source.
func TestBindAllDashOnEmbeddedStruct(t *testing.T) {
	t.Run("one source excluded", func(t *testing.T) {
		var v dashForm
		if err := dashRequest(t).BindAll(&v); err != nil {
			t.Fatal(err)
		}
		// The last source that is not excluded wins: the header.
		if want := (DashFields{"header", 4}); v.DashFields != want {
			t.Errorf("got %+v, want %+v", v.DashFields, want)
		}
	})
	t.Run("every source excluded", func(t *testing.T) {
		var v struct {
			DashFields `param:"-" query:"-" header:"-" form:"-"`
		}
		if err := dashRequest(t).BindAll(&v); err != nil {
			t.Fatal(err)
		}
		if v.DashFields != (DashFields{}) {
			t.Errorf("got %+v, want the zero value, with no default applied", v.DashFields)
		}
	})
	t.Run("the body decoder keeps its own tags", func(t *testing.T) {
		var v struct {
			DashFields `param:"-" query:"-" header:"-" form:"-"`
		}
		ctx, _ := celeristest.NewContextT(t, "POST", "/x?role=query",
			celeristest.WithContentType("application/json"),
			celeristest.WithBody([]byte(`{"Role":"body"}`)))
		if err := ctx.BindAll(&v); err != nil {
			t.Fatal(err)
		}
		if v.Role != "body" {
			t.Errorf("Role = %q, want %q from the JSON body", v.Role, "body")
		}
	})
}

// What else can sit behind the "-": a nested embed, a tag with an option, and
// the controls that must still bind.
func TestBindDashOnEmbeddedStructShapes(t *testing.T) {
	t.Run("everything below it", func(t *testing.T) {
		var v struct {
			DashNest `query:"-"`
		}
		if err := dashRequest(t).BindQuery(&v); err != nil {
			t.Fatal(err)
		}
		if v.DashFields != (DashFields{}) {
			t.Errorf("got %+v, want the zero value", v.DashFields)
		}
	})
	t.Run("with a tag option", func(t *testing.T) {
		var v struct {
			DashFields `query:"-,omitempty"`
		}
		if err := dashRequest(t).BindQuery(&v); err != nil {
			t.Fatal(err)
		}
		if v.DashFields != (DashFields{}) {
			t.Errorf("got %+v, want the zero value", v.DashFields)
		}
	})
	t.Run("no tag still promotes", func(t *testing.T) {
		var v DashNest
		if err := dashRequest(t).BindQuery(&v); err != nil {
			t.Fatal(err)
		}
		if want := (DashFields{"query", 3}); v.DashFields != want {
			t.Errorf("got %+v, want %+v", v.DashFields, want)
		}
	})
	t.Run("a field tagged - inside stays out", func(t *testing.T) {
		type Inner struct {
			Kept    string `query:"role"`
			Skipped string `query:"-"`
		}
		var v struct{ Inner }
		ctx, _ := celeristest.NewContextT(t, "GET", "/x?role=query&-=dash&Skipped=name")
		if err := ctx.BindQuery(&v); err != nil {
			t.Fatal(err)
		}
		if v.Kept != "query" || v.Skipped != "" {
			t.Errorf("got %+v, want Kept=query and Skipped empty", v.Inner)
		}
	})
}

type DashCycle struct {
	*DashCycle `query:"-"`
	X          int `query:"x"`
}

type DashLeft struct {
	DashFields `query:"-"`
}

type DashRight struct {
	DashFields
}

type DashDeep struct {
	DashNest
}

// A type reached through an excluded embed and through another path binds
// through the other one, as in encoding/json, whether that path is at the same
// depth or deeper.
func TestBindDashOnEmbeddedStructOtherPath(t *testing.T) {
	t.Run("same depth", func(t *testing.T) {
		var v struct {
			DashLeft
			DashRight
		}
		if err := dashRequest(t).BindQuery(&v); err != nil {
			t.Fatal(err)
		}
		if v.DashLeft.DashFields != (DashFields{}) {
			t.Errorf("excluded path: got %+v, want the zero value", v.DashLeft.DashFields)
		}
		if want := (DashFields{"query", 3}); v.DashRight.DashFields != want {
			t.Errorf("other path: got %+v, want %+v", v.DashRight.DashFields, want)
		}
		// The other sources take the first path, as before.
		if err := dashRequest(t).BindHeader(&v); err != nil {
			t.Fatal(err)
		}
		if want := (DashFields{"header", 4}); v.DashLeft.DashFields != want {
			t.Errorf("header, first path: got %+v, want %+v", v.DashLeft.DashFields, want)
		}
	})
	t.Run("deeper", func(t *testing.T) {
		var v struct {
			DashFields `query:"-"`
			DashDeep
		}
		if err := dashRequest(t).BindQuery(&v); err != nil {
			t.Fatal(err)
		}
		if v.DashFields != (DashFields{}) {
			t.Errorf("excluded embed: got %+v, want the zero value", v.DashFields)
		}
		if want := (DashFields{"query", 3}); v.DashNest.DashFields != want {
			t.Errorf("deeper path: got %+v, want %+v", v.DashNest.DashFields, want)
		}
	})
	t.Run("cycle", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "GET", "/x?x=5")
		var v DashCycle
		if err := ctx.BindQuery(&v); err != nil {
			t.Fatal(err)
		}
		if v.X != 5 || v.DashCycle != nil {
			t.Errorf("got X=%d embed=%v, want X=5 and nil", v.X, v.DashCycle)
		}
	})
}

// The JSON and XML bodies go to encoding/json and encoding/xml, which leave an
// embedded struct tagged "-" alone.
func TestBindBodyDashOnEmbeddedStruct(t *testing.T) {
	type body struct {
		DashFields `json:"-" xml:"-"`
		Name       string
	}
	const in = `{"Name":"n","Role":"body"}`
	var std body
	if err := json.Unmarshal([]byte(in), &std); err != nil {
		t.Fatal(err)
	}
	for ct, payload := range map[string]string{
		"application/json": in,
		"application/xml":  `<body><Name>n</Name><Role>body</Role></body>`,
	} {
		ctx, _ := celeristest.NewContextT(t, "POST", "/x",
			celeristest.WithContentType(ct), celeristest.WithBody([]byte(payload)))
		var v body
		if err := ctx.Bind(&v); err != nil {
			t.Fatalf("%s: %v", ct, err)
		}
		if v != std {
			t.Errorf("%s: got %+v, want %+v", ct, v, std)
		}
	}
}
