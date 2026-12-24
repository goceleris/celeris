package celeris

import (
	"testing"
	"unsafe"
)

// celeris#1770: Context.upgraded sits in the padding after streamTakenOnly, so the
// Context's size and the offsets of its hot fields are those of main (64-bit).
func TestContextLayoutUnchanged1770(t *testing.T) {
	if unsafe.Sizeof(uintptr(0)) != 8 {
		t.Skip("64-bit layout")
	}
	var c Context
	if got := unsafe.Sizeof(c); got != 1672 {
		t.Errorf("Sizeof(Context) = %d, want 1672", got)
	}
	if got := unsafe.Sizeof(StreamWriter{}); got != 80 {
		t.Errorf("Sizeof(StreamWriter) = %d, want 80", got)
	}
	for name, p := range map[string][2]uintptr{
		"streamWriter":    {unsafe.Offsetof(c.streamWriter), 616},
		"streamTakenOnly": {unsafe.Offsetof(c.streamTakenOnly), 624},
		"upgraded":        {unsafe.Offsetof(c.upgraded), 625},
		"streamUsed":      {unsafe.Offsetof(c.streamUsed), 628},
		"detached":        {unsafe.Offsetof(c.detached), 632},
	} {
		if p[0] != p[1] {
			t.Errorf("offset of %s = %d, want %d", name, p[0], p[1])
		}
	}
}
