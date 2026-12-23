package celeris

import (
	"reflect"
	"testing"

	"github.com/goceleris/celeris/internal/ctxkit"
)

type snapRecycled1575 struct{ n int }
type snapLeftOut1575 struct{ n int }

// A value whose type a middleware registered is held as its snapshot, or
// left out when it registered none; any other value is shared.
func TestCopyHoldsSnapshotsOfRegisteredValues1575(t *testing.T) {
	ctxkit.RegisterCopySnapshot(reflect.TypeFor[*snapRecycled1575](), func(v any) any {
		return &snapRecycled1575{n: v.(*snapRecycled1575).n}
	})
	ctxkit.RegisterCopySnapshot(reflect.TypeFor[*snapLeftOut1575](), nil)
	s := newGapStream(&mockResponseWriter{})
	defer s.Release()
	c := acquireContext(s)
	defer releaseContext(c)
	pooled := &snapRecycled1575{n: 7}
	kept := &struct{ n int }{1}
	c.Set("pooled", pooled)
	c.Set("out", &snapLeftOut1575{1})
	c.Set("kept", kept)
	r := c.Copy()
	v, ok := r.Get("pooled")
	if p, _ := v.(*snapRecycled1575); !ok || p == pooled || p.n != 7 {
		t.Fatalf("Get(pooled) = %v, %v: want a snapshot, not the stored pointer", v, ok)
	}
	if _, ok := r.Get("out"); ok {
		t.Fatal("a registered value with no snapshot is in the copy")
	}
	if v, _ := r.Get("kept"); v != kept {
		t.Fatalf("Get(kept) = %v, want the stored pointer", v)
	}
	if len(r.Keys()) != 2 {
		t.Fatalf("Keys() = %v", r.Keys())
	}
}
