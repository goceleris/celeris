package ctxkit

import (
	"reflect"
	"sync"
)

// streamHandlers holds the code pointers of the handlers that run a stream for
// as long as it lasts (MarkStreamHandler). One entry for each function literal,
// or copy of one the compiler made by inlining, not one per handler made from
// it, so it does not grow with the number of handlers.
var streamHandlers sync.Map

// MarkStreamHandler records h, a handler function, as one that runs a
// long-lived stream (middleware/sse.New), for the router to run its route's
// HTTP/2 streams on the h2 worker pool. The handler is known by its code
// pointer, which the closures of one function literal share and no other
// function has, so it is called with the very function that is returned to the
// user.
func MarkStreamHandler(h any) {
	p := reflect.ValueOf(h).Pointer()
	if _, ok := streamHandlers.Load(p); !ok {
		streamHandlers.Store(p, struct{}{})
	}
}

// IsStreamHandler reports whether h, a handler function, was recorded by
// MarkStreamHandler. It is asked at registration only.
func IsStreamHandler(h any) bool {
	_, ok := streamHandlers.Load(reflect.ValueOf(h).Pointer())
	return ok
}
