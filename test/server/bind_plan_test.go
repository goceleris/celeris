package celeris_test

import (
	"errors"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// --- embedded graphs: the field list is built per type, as encoding/json does -

type CycA struct {
	*CycB
	X int `query:"x"`
}
type CycB struct {
	*CycA
	Y int `query:"y"`
}

type Cyc3A struct {
	*Cyc3B
	*Cyc3C
	X int `query:"x"`
}
type Cyc3B struct {
	*Cyc3A
	*Cyc3C
	Y int `query:"y"`
}
type Cyc3C struct {
	*Cyc3A
	*Cyc3B
	Z int `query:"z"`
}

// A cycle through embedded pointers costs a lookup per request, whether or
// not values arrive, and allocates nothing the request did not need.
func TestEmbeddedPointerCyclesAreCheap(t *testing.T) {
	t.Run("two types", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "GET", "/x?x=1&y=2")
		var v CycA
		start := time.Now()
		if err := ctx.BindQuery(&v); err != nil {
			t.Fatal(err)
		}
		if v.X != 1 || v.CycB == nil || v.Y != 2 {
			t.Errorf("X=%d Y=%d B=%v", v.X, v.Y, v.CycB)
		}
		if inner := v.CycB; inner.CycA != nil {
			t.Error("the cycle was followed: the embedded pointer reached its own type again")
		}
		ctx2, _ := celeristest.NewContextT(t, "GET", "/x")
		var w CycA
		if err := ctx2.BindAll(&w); err != nil || w.CycB != nil {
			t.Errorf("no values: err = %v, embedded pointer allocated = %v", err, w.CycB != nil)
		}
		if el := time.Since(start); el > 200*time.Millisecond {
			t.Errorf("took %v", el)
		}
	})
	t.Run("three types", func(t *testing.T) {
		start := time.Now()
		ctx, _ := celeristest.NewContextT(t, "GET", "/x?x=1&y=2&z=3")
		var v Cyc3A
		if err := ctx.BindQuery(&v); err != nil {
			t.Fatal(err)
		}
		if v.X != 1 || v.Y != 2 || v.Z != 3 {
			t.Errorf("got X=%d Y=%d Z=%d", v.X, v.Y, v.Z)
		}
		ctx2, _ := celeristest.NewContextT(t, "GET", "/x")
		var w Cyc3A
		if err := ctx2.BindAll(&w); err != nil {
			t.Fatal(err)
		}
		if el := time.Since(start); el > 200*time.Millisecond {
			t.Errorf("took %v", el)
		}
	})
}

type Deep5 struct {
	E int `query:"e"`
}
type Deep4 struct {
	*Deep5
	D int `query:"d"`
}
type deep3 struct {
	Deep4
	C int `query:"c"`
}
type Deep2 struct {
	*deep3
	B int `query:"b"`
}
type Deep1 struct {
	Deep2
	A int `query:"a"`
}

func TestDeepEmbeddingBindsEveryLevel(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?a=1&b=2&c=3&d=4&e=5")
	var v Deep1
	err := ctx.BindQuery(&v)
	// deep3 is an unexported type embedded by pointer: a value for a field
	// behind it cannot be stored (encoding/json reports the same).
	if err == nil {
		t.Fatalf("want an error for the unexported embedded pointer, got %+v", v)
	}
	var plain *celeris.HTTPError
	if errors.As(err, &plain) {
		t.Errorf("a mistake in the struct is not a client error: %v", err)
	}
	pre := Deep1{Deep2: Deep2{deep3: &deep3{Deep4: Deep4{Deep5: &Deep5{}}}}}
	ctx, _ = celeristest.NewContextT(t, "GET", "/x?a=1&b=2&c=3&d=4&e=5")
	if err := ctx.BindQuery(&pre); err != nil {
		t.Fatal(err)
	}
	if pre.A != 1 || pre.B != 2 || pre.C != 3 || pre.D != 4 || pre.E != 5 {
		t.Errorf("preallocated: got %+v", pre)
	}
}

type Deep3x struct {
	*Deep5
	C int `query:"c"`
}
type Deep2x struct {
	Deep3x
	B int `query:"b"`
}
type Deep1x struct {
	*Deep2x
	A int `query:"a"`
}

func TestDeepEmbeddingAllocatesTheChainOnDemand(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?a=1&e=5")
	var v Deep1x
	if err := ctx.BindQuery(&v); err != nil {
		t.Fatal(err)
	}
	if v.A != 1 || v.Deep2x == nil || v.Deep5 == nil || v.E != 5 {
		t.Errorf("got %+v", v)
	}
	ctx, _ = celeristest.NewContextT(t, "GET", "/x?a=1")
	var w Deep1x
	if err := ctx.BindQuery(&w); err != nil || w.Deep2x != nil {
		t.Errorf("a request that sets nothing inside allocated %v, err = %v", w.Deep2x, err)
	}
}

// --- dominance: the shallowest field with a key wins ---------------------

type DomIn struct {
	ID int `query:"id"`
	N  int `query:"n"`
}
type DomOut struct {
	DomIn
	ID int `query:"id"`
}

func TestShallowerFieldHidesTheDeeperOneWithTheSameKey(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?id=5&n=6")
	var v DomOut
	if err := ctx.BindQuery(&v); err != nil {
		t.Fatal(err)
	}
	if v.ID != 5 || v.DomIn.ID != 0 || v.N != 6 {
		t.Errorf("got %+v, want the outer ID set and the hidden inner one left alone", v)
	}
}

type DomHeaderIn struct {
	ID int `query:"id" header:"x-id"`
}
type DomHeaderOut struct {
	DomHeaderIn
	ID int `query:"id"`
}

func TestHidingIsPerSource(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?id=5", celeristest.WithHeader("X-Id", "8"))
	var v DomHeaderOut
	if err := ctx.BindAll(&v); err != nil {
		t.Fatal(err)
	}
	if v.ID != 5 || v.DomHeaderIn.ID != 8 {
		t.Errorf("got %+v, want outer 5 from the query and inner 8 from the header", v)
	}
}

// Fields at the same depth with the same key all bind: nothing is dropped as
// ambiguous (encoding/json drops both).
func TestSameDepthSameKeyBindsEveryField(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?id=5")
	var v struct {
		ID    int    `query:"id"`
		IDStr string `query:"id"`
	}
	if err := ctx.BindQuery(&v); err != nil || v.ID != 5 || v.IDStr != "5" {
		t.Fatalf("got %+v, err = %v", v, err)
	}
}

// --- a malformed source is reported only when the struct binds from it ----

func TestMalformedSourceIsReportedOnlyWhenTheStructBindsFromIt(t *testing.T) {
	type jsonOnly struct {
		A int `json:"a"`
	}
	type withQuery struct {
		ID int `query:"id" json:"id"`
	}
	type withForm struct {
		Name string `form:"name" json:"name"`
	}
	type noBody struct {
		ID int `query:"id" json:"-" xml:"-"`
	}
	json := []celeristest.Option{celeristest.WithContentType("application/json"), celeristest.WithBody([]byte(`{"a":1}`))}
	badJSON := []celeristest.Option{celeristest.WithContentType("application/json"), celeristest.WithBody([]byte(`{`))}

	t.Run("query", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "POST", "/x?x=%zz", json...)
		var v jsonOnly
		if err := ctx.BindAll(&v); err != nil || v.A != 1 {
			t.Errorf("BindAll on a struct with no query field: err = %v, A = %d, want none and 1", err, v.A)
		}
		ctx, _ = celeristest.NewContextT(t, "POST", "/x?id=%zz", json...)
		var w withQuery
		if err := ctx.BindAll(&w); statusOf(err) != 400 {
			t.Errorf("BindAll on a struct with a query field: err = %v, want 400", err)
		}
		ctx, _ = celeristest.NewContextT(t, "GET", "/x?x=%zz")
		if err := ctx.BindQuery(&v); statusOf(err) != 400 {
			t.Errorf("BindQuery called directly: err = %v, want 400 whatever the struct", err)
		}
	})
	t.Run("form", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "POST", "/x", formOpts("x=%zz")...)
		var v jsonOnly
		if err := ctx.BindAll(&v); err != nil {
			t.Errorf("BindAll on a struct with no form field: err = %v, want none", err)
		}
		ctx, _ = celeristest.NewContextT(t, "POST", "/x", formOpts("name=%zz")...)
		var w withForm
		if err := ctx.BindAll(&w); statusOf(err) != 400 {
			t.Errorf("BindAll on a struct with a form field: err = %v, want 400", err)
		}
		ctx, _ = celeristest.NewContextT(t, "POST", "/x", formOpts("x=%zz")...)
		if err := ctx.BindForm(&v); statusOf(err) != 400 {
			t.Errorf("BindForm called directly: err = %v, want 400 whatever the struct", err)
		}
	})
	t.Run("body", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "POST", "/x?id=1", badJSON...)
		var v noBody
		if err := ctx.BindAll(&v); err != nil || v.ID != 1 {
			t.Errorf("BindAll on a struct the body decoders cannot fill: err = %v, ID = %d, want none and 1", err, v.ID)
		}
		ctx, _ = celeristest.NewContextT(t, "POST", "/x", badJSON...)
		var w withQuery
		if err := ctx.BindAll(&w); statusOf(err) != 400 {
			t.Errorf("BindAll on a struct the body can fill: err = %v, want 400", err)
		}
		ctx, _ = celeristest.NewContextT(t, "POST", "/x", badJSON...)
		if err := ctx.Bind(&v); statusOf(err) != 400 {
			t.Errorf("Bind called directly: err = %v, want 400", err)
		}
	})
}

// The parse error stays in the chain; the response body is the fixed message.
func TestMalformedQueryParseErrorIsReachable(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?id=%zz")
	var v struct {
		ID int `query:"id"`
	}
	err := ctx.BindQuery(&v)
	var he *celeris.HTTPError
	if !errors.As(err, &he) || he.Message != "celeris: invalid query string" || he.Err == nil {
		t.Fatalf("err = %v", err)
	}
}

// --- benchmarks: per-request cost of the binders ---------------------------

type benchPlain struct {
	ID   int      `query:"id"`
	Page int      `query:"page" default:"1"`
	Q    string   `query:"q"`
	Tags []string `query:"tag"`
	Flag bool     `query:"flag"`
}

type BenchBase struct {
	Page int `query:"page" default:"1"`
	Size int `query:"size" default:"20"`
}
type benchEmbedded struct {
	BenchBase
	ID int    `query:"id"`
	Q  string `query:"q"`
}

func benchBind(b *testing.B, v func() any) {
	ctx, _ := celeristest.NewContext("GET", "/x?id=7&page=3&q=hello&tag=a&tag=b&flag")
	defer celeristest.ReleaseContext(ctx)
	b.ReportAllocs()
	for b.Loop() {
		if err := ctx.BindQuery(v()); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkBindQueryPlain(b *testing.B) {
	var v benchPlain
	benchBind(b, func() any { v = benchPlain{}; return &v })
}

func BenchmarkBindQueryEmbedded(b *testing.B) {
	var v benchEmbedded
	benchBind(b, func() any { v = benchEmbedded{}; return &v })
}

func BenchmarkBindQueryEmbeddedCycle(b *testing.B) {
	var v Cyc3A
	benchBind(b, func() any { v = Cyc3A{}; return &v })
}

func BenchmarkBindAllEmbedded(b *testing.B) {
	ctx, _ := celeristest.NewContext("GET", "/x?id=7&q=hello", celeristest.WithHeader("X-Trace", "t"))
	defer celeristest.ReleaseContext(ctx)
	var v struct {
		BenchBase
		ID    int    `query:"id" param:"id"`
		Q     string `query:"q"`
		Trace string `header:"x-trace"`
	}
	b.ReportAllocs()
	for b.Loop() {
		if err := ctx.BindAll(&v); err != nil {
			b.Fatal(err)
		}
	}
}
