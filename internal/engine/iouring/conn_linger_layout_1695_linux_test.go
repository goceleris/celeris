//go:build linux

package iouring

import (
	"testing"
	"unsafe"
)

// TestConnStateLingerFieldsAreLast1695: the lingering close's fields
// (celeris#1695) come after every field connState had before them, so none of
// those moved, and the struct stays in the 640-byte size class it was in (624
// bytes on 64-bit before; the two small fields took the tail padding and
// lingerDue one more word).
func TestConnStateLingerFieldsAreLast1695(t *testing.T) {
	var cs connState
	last := unsafe.Offsetof(cs.recvOutstanding)
	if unsafe.Offsetof(cs.linger) <= last || unsafe.Offsetof(cs.lingerBytes) <= last || unsafe.Offsetof(cs.lingerDue) <= last {
		t.Fatalf("the linger fields are not after recvOutstanding (%d): %d %d %d", last,
			unsafe.Offsetof(cs.linger), unsafe.Offsetof(cs.lingerBytes), unsafe.Offsetof(cs.lingerDue))
	}
	if unsafe.Sizeof(uintptr(0)) == 8 {
		if last != 618 {
			t.Errorf("recvOutstanding is at %d, was 618 on main: a field before it moved", last)
		}
		if sz := unsafe.Sizeof(cs); sz > 640 {
			t.Errorf("connState is %d bytes, over the 640-byte size class", sz)
		}
	}
}
