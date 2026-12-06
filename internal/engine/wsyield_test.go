package engine

import "testing"

// The rule of WSYieldRead, read by read: a big read (at least half the buffer)
// does not yield and marks the connection; the next read that is not big clears
// the mark and does not yield; any other read yields.
func TestWSYieldReadRule(t *testing.T) {
	const buf = 8192
	var r WSYieldRead
	steps := []struct {
		n     int
		yield bool
		big   bool // the mark after the read
	}{
		{256, true, false},
		{buf/WSBigReadDiv - 1, true, false},
		{buf / WSBigReadDiv, false, true},
		{buf, false, true},
		{buf, false, true},
		{10, false, false}, // the tail clears the mark
		{10, true, false},
		{buf, false, true},
		{buf / 2, false, true}, // a big read after a big read: still marked
		{buf/2 - 1, false, false},
		{1, true, false},
	}
	for i, s := range steps {
		if got := r.Note(s.n, buf); got != s.yield || r.Big() != s.big {
			t.Fatalf("step %d (%d bytes): yield %v mark %v, want yield %v mark %v", i, s.n, got, r.Big(), s.yield, s.big)
		}
	}
}

// Half is exact for an odd buffer: n*2 >= bufSize.
func TestWSYieldReadOddBuffer(t *testing.T) {
	var r WSYieldRead
	if r.Note(4096, 8193) != true {
		t.Fatal("4096 of an 8193-byte buffer is under half")
	}
	if r.Note(4097, 8193) != false || !r.Big() {
		t.Fatal("4097 of an 8193-byte buffer is at least half")
	}
}
