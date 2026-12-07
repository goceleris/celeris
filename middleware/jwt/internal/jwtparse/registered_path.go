package jwtparse

import (
	"reflect"
	"sync"
)

// registeredPath describes where a claims type embeds RegisteredClaims: the
// field index path from the struct (after the outer pointer) to the embedded
// RegisteredClaims or *RegisteredClaims, found by Go's promotion rules for
// fields: the shallowest depth wins, two at the same depth are ambiguous (and
// so not promoted).
type registeredPath struct {
	ok bool
	// index is the path of embedded fields; the last one is the
	// RegisteredClaims or *RegisteredClaims field.
	index []int
	// throughPointer is true when a field on the path before the last one is
	// a pointer. The promoted method then dereferences that pointer, which
	// may be nil, so the path is walked with reflect instead.
	throughPointer bool
}

var (
	registeredPaths   sync.Map // reflect.Type -> registeredPath
	registeredType    = reflect.TypeFor[RegisteredClaims]()
	registeredPtrType = reflect.TypeFor[*RegisteredClaims]()
)

// maxEmbedDepth bounds the search through embedded fields (and so a type that
// embeds a pointer to itself).
const maxEmbedDepth = 8

// registeredPathOf returns the cached path for t (a claims type, usually a
// pointer to a struct). It reads the type only, never a value.
func registeredPathOf(t reflect.Type) registeredPath {
	if v, ok := registeredPaths.Load(t); ok {
		return v.(registeredPath)
	}
	p := findRegisteredPath(t)
	registeredPaths.Store(t, p)
	return p
}

func findRegisteredPath(t reflect.Type) registeredPath {
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return registeredPath{}
	}
	type node struct {
		t     reflect.Type
		index []int
		ptr   bool
	}
	level := []node{{t: t}}
	for depth := 0; depth < maxEmbedDepth && len(level) > 0; depth++ {
		var found []registeredPath
		var next []node
		for _, n := range level {
			for i := range n.t.NumField() {
				f := n.t.Field(i)
				if !f.Anonymous {
					continue
				}
				idx := append(append([]int(nil), n.index...), i)
				if f.Type == registeredType || f.Type == registeredPtrType {
					found = append(found, registeredPath{ok: true, index: idx, throughPointer: n.ptr})
					continue
				}
				ft, ptr := f.Type, n.ptr
				if ft.Kind() == reflect.Pointer {
					ft, ptr = ft.Elem(), true
				}
				if ft.Kind() == reflect.Struct {
					next = append(next, node{t: ft, index: idx, ptr: ptr})
				}
			}
		}
		switch len(found) {
		case 0:
			level = next
		case 1:
			return found[0]
		default:
			return registeredPath{} // ambiguous at this depth: not promoted
		}
	}
	return registeredPath{}
}

// walkRegistered follows p through the value of claims. A nil pointer
// anywhere on the path (the outer one, an intermediate one, or the embedded
// *RegisteredClaims itself) means the token has no registered claims: it
// returns nil. The result points into claims when claims is a pointer.
func walkRegistered(claims Claims, p registeredPath) *RegisteredClaims {
	v := reflect.ValueOf(claims)
	for _, i := range p.index {
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return nil
			}
			v = v.Elem()
		}
		v = v.Field(i)
	}
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return nil
		}
		return (*RegisteredClaims)(v.UnsafePointer())
	}
	if v.CanAddr() {
		return (*RegisteredClaims)(v.Addr().UnsafePointer())
	}
	// Not reached: walkRegistered is used only for a path through a pointer,
	// and a field reached through a pointer is addressable.
	rc := v.Interface().(RegisteredClaims)
	return &rc
}
