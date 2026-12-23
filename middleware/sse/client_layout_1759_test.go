//go:build amd64 || arm64

package sse

import (
	"testing"
	"unsafe"

	"github.com/goceleris/celeris"
)

// celeris#1759 adds one field to Client, abort, for a Close that ends a parked
// write: the copy of the writer that releaseClient does not nil. The write path
// never reads it. It is the last field, so every field a write reads stays where
// it was, and the Client stays in the 160-byte size class of its 152 bytes
// (64-bit). The checks are compile-time, as broker_layout_test.go's: a change of
// layout fails the build of the tests on amd64 and arm64.
var zeroClient1759 Client

var (
	_ [0]byte   = [unsafe.Offsetof(zeroClient1759.sw)]byte{}
	_ [8]byte   = [unsafe.Offsetof(zeroClient1759.ctx)]byte{}
	_ [72]byte  = [unsafe.Offsetof(zeroClient1759.mu)]byte{}
	_ [80]byte  = [unsafe.Offsetof(zeroClient1759.state)]byte{}
	_ [88]byte  = [unsafe.Offsetof(zeroClient1759.queue)]byte{}
	_ [144]byte = [unsafe.Offsetof(zeroClient1759.pre)]byte{}
	_ [152]byte = [unsafe.Offsetof(zeroClient1759.abort)]byte{} // the new field, the last
	_ [160]byte = [unsafe.Sizeof(zeroClient1759)]byte{}         // main's 152 plus 8: the same size class
)

var zeroStreamWriter1759 celeris.StreamWriter

// StreamWriter at most 80 bytes, at compile time (a size over 80 makes the
// array length negative): the write path goes through it, and its comment in
// context_response.go and before_send_test.go hold it to 80 bytes, one size class
// for every streamed response.
var _ [80 - unsafe.Sizeof(zeroStreamWriter1759)]byte

// TestClientLayout1759 logs the numbers and checks that StreamWriter has not
// grown.
func TestClientLayout1759(t *testing.T) {
	var sw celeris.StreamWriter
	if n := unsafe.Sizeof(sw); n > 80 {
		t.Fatalf("StreamWriter is %d bytes, want at most 80", n)
	}
	t.Logf("Client %d bytes (main 152, size class 160): sw %d, mu %d, state %d, queue %d, pre %d, abort %d; StreamWriter %d bytes (at most 80)",
		unsafe.Sizeof(zeroClient1759), unsafe.Offsetof(zeroClient1759.sw), unsafe.Offsetof(zeroClient1759.mu), unsafe.Offsetof(zeroClient1759.state),
		unsafe.Offsetof(zeroClient1759.queue), unsafe.Offsetof(zeroClient1759.pre), unsafe.Offsetof(zeroClient1759.abort), unsafe.Sizeof(sw))
}
