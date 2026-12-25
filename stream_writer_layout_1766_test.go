//go:build amd64 || arm64

// The sizes and offsets are those of the 64-bit platforms (celeris#1541).

package celeris

import (
	"testing"
	"unsafe"
)

// The Context pins, both directions at compile time (a size or offset other
// than main's makes one of the two array lengths negative), so that a linux
// vet or build of the package checks them for amd64 and arm64 too, not only a
// run on the machine that happens to run the tests.
var (
	zeroContext1766 Context

	_ [1672 - unsafe.Sizeof(zeroContext1766)]byte
	_ [unsafe.Sizeof(zeroContext1766) - 1672]byte
	_ [616 - unsafe.Offsetof(zeroContext1766.streamWriter)]byte
	_ [unsafe.Offsetof(zeroContext1766.streamWriter) - 616]byte
	_ [80 - unsafe.Sizeof(StreamWriter{})]byte
	_ [unsafe.Sizeof(StreamWriter{}) - 80]byte
)

func TestStreamWriterAndContextLayout1766(t *testing.T) {
	var c Context
	if n := unsafe.Sizeof(StreamWriter{}); n != 80 {
		t.Errorf("StreamWriter is %d bytes, want 80", n)
	}
	if n := unsafe.Sizeof(c.streamWriter); n != 8 {
		t.Errorf("Context.streamWriter is %d bytes, want 8", n)
	}
	if n, off, off2 := unsafe.Sizeof(c), unsafe.Offsetof(c.streamWriter), unsafe.Offsetof(c.streamTakenOnly); n != 1672 || off != 616 || off2 != 624 {
		t.Errorf("Context is %d bytes with streamWriter at %d and streamTakenOnly at %d, want 1672, 616 and 624 (main 0f0ca768)", n, off, off2)
	}
}
