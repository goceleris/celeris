package celeris_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"

	"github.com/goceleris/celeris/celeristest"
)

// A body type with no exported fields that decodes itself (json.Unmarshaler).
type rvSelfDecoding struct{ got string }

func (r *rvSelfDecoding) UnmarshalJSON(b []byte) error { r.got = string(b); return nil }

// BindAll on such a type: before the PR Bind ran and UnmarshalJSON saw the body.
func TestBindAllCallsUnmarshalJSONOnAFieldlessType(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType("application/json"), celeristest.WithBody([]byte(`{"a":1}`)))
	var v rvSelfDecoding
	if err := ctx.BindAll(&v); err != nil {
		t.Fatal(err)
	}
	var j rvSelfDecoding
	_ = json.Unmarshal([]byte(`{"a":1}`), &j)
	if v.got != `{"a":1}` {
		t.Errorf("UnmarshalJSON not called by BindAll (got %q); json.Unmarshal gives %q", v.got, j.got)
	}
}

// Exported embedding whose Unmarshaler is promoted, with every exported field excluded.
type RvDecInner struct{ got string }

func (r *RvDecInner) UnmarshalJSON(b []byte) error { r.got = string(b); return nil }

func TestBindAllPromotedUnmarshaler(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType("application/json"), celeristest.WithBody([]byte(`{"a":2}`)))
	var v struct {
		RvDecInner
		Skip int `json:"-" xml:"-"`
	}
	if err := ctx.BindAll(&v); err != nil {
		t.Fatal(err)
	}
	if v.got != `{"a":2}` {
		t.Errorf("promoted UnmarshalJSON not called by BindAll (got %q)", v.got)
	}
}

// A struct with no json tags at all binds from the body and reports a bad one.
func TestNoJSONTagsStillBindsBody(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType("application/json"), celeristest.WithBody([]byte(`{"Name":"a"}`)))
	var v struct{ Name string }
	if err := ctx.BindAll(&v); err != nil || v.Name != "a" {
		t.Errorf("%v %+v", err, v)
	}
	ctx2, _ := celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType("application/json"), celeristest.WithBody([]byte(`{bad`)))
	var w struct{ Name string }
	if err := ctx2.BindAll(&w); statusOf(err) != 400 {
		t.Errorf("bad body, no json tags: %v", err)
	}
	// Every exported field excluded from json and xml: a bad body is skipped.
	ctx3, _ := celeristest.NewContextT(t, "POST", "/x?n=1",
		celeristest.WithContentType("application/json"), celeristest.WithBody([]byte(`{bad`)))
	var x struct {
		N int `query:"n" json:"-" xml:"-"`
	}
	if err := ctx3.BindAll(&x); err != nil || x.N != 1 {
		t.Errorf("excluded fields: %v %+v", err, x)
	}
	// json:"-," is the key "-", not an exclusion.
	ctx4, _ := celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType("application/json"), celeristest.WithBody([]byte(`{"-":3}`)))
	var y struct {
		D int `json:"-," xml:"-"` //nolint:staticcheck // "-," is the key "-" in encoding/json, the case under test
	}
	if err := ctx4.BindAll(&y); err != nil || y.D != 3 {
		t.Errorf(`json:"-,": %v %+v`, err, y)
	}
}

// The same type reached by two embedding paths at one depth is bound through
// the first path only (encoding/json binds neither).
type RvT struct {
	X int `query:"x"`
}
type RvPathA struct{ RvT }
type RvPathB struct{ RvT }

func TestSameTypeTwoPathsSameDepth(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?x=1")
	var v struct {
		RvPathA
		RvPathB
	}
	if err := ctx.BindQuery(&v); err != nil {
		t.Fatal(err)
	}
	t.Logf("A.X=%d B.X=%d", v.RvPathA.X, v.RvPathB.X)
	if v.RvPathA.X != 1 || v.RvPathB.X != 0 {
		t.Errorf("want the first path bound and the second left alone; got A.X=%d B.X=%d", v.RvPathA.X, v.RvPathB.X)
	}
}

// Different types, same key, same depth: both bind (documented deviation).
type RvK1 struct {
	ID int `query:"id"`
}
type RvK2 struct {
	ID string `query:"id"`
}

func TestDifferentTypesSameKeySameDepth(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?id=5")
	var v struct {
		RvK1
		RvK2
	}
	if err := ctx.BindQuery(&v); err != nil || v.RvK1.ID != 5 || v.RvK2.ID != "5" {
		t.Errorf("%v %+v", err, v)
	}
}

// The plan cache under concurrency, many struct types and generic instances.
type rvGen[T any] struct {
	V T `query:"v"`
}

func TestPlanCacheConcurrent(t *testing.T) {
	var wg sync.WaitGroup
	for g := range 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 200 {
				ctx, _ := celeristest.NewContext("GET", fmt.Sprintf("/x?v=%d&x=%d", i, g))
				var a rvGen[int]
				var b rvGen[string]
				var c rvGen[*int]
				var d RvSelf
				for _, v := range []any{&a, &b, &c, &d} {
					if err := ctx.BindAll(v); err != nil {
						t.Error(err)
					}
				}
				if a.V != i || b.V != fmt.Sprint(i) || c.V == nil || *c.V != i || d.X != g || d.RvSelf != nil {
					t.Errorf("g%d i%d: %v %q %v %+v", g, i, a.V, b.V, c.V, d)
				}
				celeristest.ReleaseContext(ctx)
			}
		}()
	}
	wg.Wait()
	// reflect.StructOf types: each is a new cache entry, never evicted.
	for i := range 3 {
		st := reflect.StructOf([]reflect.StructField{{Name: "V", Type: reflect.TypeOf(0), Tag: reflect.StructTag(fmt.Sprintf(`query:"v%d"`, i))}})
		ctx, _ := celeristest.NewContext("GET", fmt.Sprintf("/x?v%d=4", i))
		p := reflect.New(st)
		if err := ctx.BindQuery(p.Interface()); err != nil || p.Elem().Field(0).Int() != 4 {
			t.Errorf("StructOf: %v", err)
		}
		celeristest.ReleaseContext(ctx)
	}
}

type selfFailing struct{}

func (r *selfFailing) UnmarshalJSON([]byte) error { return errors.New("not for me") }

// A type that decodes itself binds from the body: its error is reported, not
// dropped.
func TestBindAllReportsTheErrorOfATypeThatDecodesItself(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType("application/json"), celeristest.WithBody([]byte(`{"a":1}`)))
	var v selfFailing
	if err := ctx.BindAll(&v); statusOf(err) != 400 {
		t.Errorf("err = %v, want a 400 carrying the Unmarshaler's error", err)
	}
}
