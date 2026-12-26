//go:build linux

package celeris_test

import (
	"testing"

	"github.com/goceleris/celeris"
)

// celeris#886 item 1: an HTTP/2 stream has no hook on the native engines
// either, so the SetWSErrorHandler function is never called there. Not run on
// a laptop (linux only).
func TestSetWSErrorHandlerNeverCalledOnH2Native886(t *testing.T) {
	for _, e := range []struct {
		name string
		eng  celeris.EngineType
	}{{"epoll", celeris.Epoll}, {"io_uring", celeris.IOUring}, {"adaptive", celeris.Adaptive}} {
		t.Run(e.name, func(t *testing.T) {
			if n := neverCalled886(t, e.eng, celeris.H2C); n != 0 {
				t.Errorf("%s called the SetWSErrorHandler function %d times on an HTTP/2 stream: the godoc says it never does", e.name, n)
			}
		})
	}
}
