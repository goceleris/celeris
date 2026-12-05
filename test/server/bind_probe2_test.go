package celeris_test

import (
	"encoding/json"
	"errors"
	"net/url"
	"testing"
	"time"

	"github.com/goceleris/celeris/celeristest"
)

type RvSelf struct {
	*RvSelf
	X int `query:"x" json:"X"`
}

// Exported self-embedding: encoding/json sets the top X only and leaves the
// pointer nil.
func TestProbe2ExportedSelfPointerChain(t *testing.T) {
	var j RvSelf
	_ = json.Unmarshal([]byte(`{"X":5}`), &j)
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?x=5")
	var n RvSelf
	if err := ctx.BindQuery(&n); err != nil {
		t.Fatalf("BindQuery: %v", err)
	}
	depth := 0
	for p := n.RvSelf; p != nil; p = p.RvSelf {
		depth++
	}
	if depth != 0 {
		t.Errorf("X=%d and a chain of %d nested *RvSelf was allocated (encoding/json: X=%d, nil)", n.X, depth, j.X)
	}
}

type rvSelfLower struct {
	*rvSelfLower     //nolint:unused // embedded for the walk
	X            int `query:"x"`
}

// Unexported self-embedding: ?x=5 must bind the top X (it is reachable and
// dominant) without error, as encoding/json does.
func TestProbe2UnexportedSelfPointerValueErrors(t *testing.T) {
	var j rvSelfLower
	jerr := json.Unmarshal([]byte(`{"X":5}`), &j)
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?x=5")
	var n rvSelfLower
	if err := ctx.BindQuery(&n); err != nil {
		t.Errorf("BindQuery: %v (encoding/json: X=%d err=%v)", err, j.X, jerr)
	}
}

type RvShadowIn struct {
	ID int `query:"id"`
}
type RvShadowOut struct {
	RvShadowIn
	ID int `query:"id"`
}

func TestProbe2ExportedShadowing(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?id=5")
	var o RvShadowOut
	if err := ctx.BindQuery(&o); err != nil {
		t.Fatal(err)
	}
	if o.RvShadowIn.ID != 0 {
		t.Errorf("shadowed inner ID = %d, encoding/json leaves 0", o.RvShadowIn.ID)
	}
}

type RvP struct {
	*RvP
	*RvQ
	X int `query:"x"`
}
type RvQ struct {
	*RvP
	*RvQ
}

func TestProbe2TwoWayCycleCost(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x")
	var v RvP
	start := time.Now()
	for range 10 {
		_ = ctx.BindQuery(&v)
	}
	t.Logf("two-way embedded cycle, BindQuery with no query: %v per call", time.Since(start)/10)
	start = time.Now()
	for range 10 {
		_ = ctx.BindAll(&v)
	}
	t.Logf("two-way embedded cycle, BindAll with no query: %v per call", time.Since(start)/10)
}

// The godoc: "errors.As finds the *BindError, the decoder error and the parse
// error". For a bad query string the parse error is a *url.EscapeError.
func TestProbe2QueryParseErrorType(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?id=%zz")
	var v struct {
		ID int `query:"id"`
	}
	err := ctx.BindQuery(&v)
	var ee url.EscapeError
	if !errors.As(err, &ee) {
		t.Errorf("errors.As(err, *url.EscapeError) false for %v", err)
	}
	ctx2, _ := celeristest.NewContextT(t, "POST", "/x", formOpts("id=%zz")...)
	if err := ctx2.BindForm(&struct {
		ID int `form:"id"`
	}{}); !errors.As(err, &ee) {
		t.Errorf("form: errors.As(err, url.EscapeError) false for %v", err)
	}
}
