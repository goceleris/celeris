package ctxkit

import (
	"reflect"
	"sync"
	"sync/atomic"
)

// The types of the values an in-tree middleware stores on a Context with Set
// and gives back to a pool when the request ends, each with what
// Context.Copy holds for it (celeris#1575): a snapshot, or nothing. A copy can
// outlive the request; the pooled value it would otherwise share is handed to
// a later request.
var (
	copySnapshots sync.Map // reflect.Type -> func(any) any (nil: left out)
	copyAny       atomic.Bool
)

// RegisterCopySnapshot records that a value of type t, stored with
// Context.Set, is recycled when its request ends. Context.Copy holds
// snapshot(v) for it, a value that shares nothing recycled with v; with a nil
// snapshot it leaves the value out. Called from a middleware's init.
func RegisterCopySnapshot(t reflect.Type, snapshot func(v any) any) {
	copySnapshots.Store(t, snapshot)
	copyAny.Store(true)
}

// CopySnapshot returns what Context.Copy holds for v, a stored value that is
// not a string, and false when the copy leaves it out. A value of a type
// nobody registered is held as it is.
func CopySnapshot(v any) (any, bool) {
	if v == nil || !copyAny.Load() {
		return v, true
	}
	fn, ok := copySnapshots.Load(reflect.TypeOf(v))
	if !ok {
		return v, true
	}
	snap, _ := fn.(func(any) any)
	if snap == nil {
		return nil, false
	}
	out := snap(v)
	return out, out != nil
}
