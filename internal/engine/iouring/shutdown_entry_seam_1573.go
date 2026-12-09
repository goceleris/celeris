//go:build linux

package iouring

import "sync/atomic"

// shutdownEntrySeam is called by Worker.shutdown right after it has raised
// connsClosing (celeris#1573), on the worker thread: a test that blocks in it
// keeps the worker at the point from which Engine.Abandon's walk finds the conn
// table closing and walks nothing. One atomic load per worker shutdown; nil
// outside tests.
var shutdownEntrySeam atomic.Pointer[func(w *Worker)]
