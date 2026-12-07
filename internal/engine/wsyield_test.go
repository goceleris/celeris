package engine

import (
	"encoding/binary"
	"math/rand/v2"
	"testing"
)

const testBuf = 8192

// clientFrame builds a masked client frame (the masking key is 0, so the
// payload bytes are the bytes on the wire; the tracker never looks at them).
func clientFrame(fin bool, op byte, n int) []byte {
	b0 := op
	if fin {
		b0 |= 0x80
	}
	var h []byte
	switch {
	case n <= 125:
		h = []byte{b0, 0x80 | byte(n)}
	case n <= 0xffff:
		h = []byte{b0, 0x80 | 126, 0, 0}
		binary.BigEndian.PutUint16(h[2:], uint16(n))
	default:
		h = make([]byte, 10)
		h[0], h[1] = b0, 0x80|127
		binary.BigEndian.PutUint64(h[2:], uint64(n))
	}
	h = append(h, 0, 0, 0, 0) // masking key
	return append(h, make([]byte, n)...)
}

// refEnds is a reference parser, deliberately naive and unrelated to the
// tracker's state machine: it takes the whole byte stream, walks the frames
// in order and returns the offset just past the last byte of every small
// message (a message whose frames, headers included, add up to at most buf
// bytes; a control frame is one on its own). It stops at the first frame that
// is not a valid client frame, and it ignores an incomplete frame at the end.
func refEnds(b []byte, buf int) []int {
	var ends []int
	pos := 0
	open := false // a fragmented data message is open
	wire := 0     // its wire size so far
	for {
		if len(b)-pos < 2 {
			return ends
		}
		b0, b1 := b[pos], b[pos+1]
		fin, rsv, op := b0&0x80 != 0, b0&0x70, int(b0&0x0f)
		masked, l7 := b1&0x80 != 0, int(b1&0x7f)
		if !masked || rsv&0x30 != 0 {
			return ends
		}
		hl := 2 + 4
		n := uint64(l7)
		switch l7 {
		case 126:
			hl += 2
			if len(b)-pos < hl {
				return ends
			}
			n = uint64(b[pos+2])*256 + uint64(b[pos+3])
		case 127:
			hl += 8
			if len(b)-pos < hl {
				return ends
			}
			n = binary.BigEndian.Uint64(b[pos+2 : pos+10])
			if n >= 1<<63 {
				return ends
			}
		}
		if len(b)-pos < hl {
			return ends
		}
		switch op {
		case 0:
			if !open {
				return ends
			}
		case 1, 2:
			if open {
				return ends
			}
			wire = 0
		case 8, 9, 10:
			if !fin || n > 125 {
				return ends
			}
		default:
			return ends
		}
		if uint64(len(b)-pos-hl) < n {
			return ends // the frame is not complete in b
		}
		end := pos + hl + int(n)
		if op >= 8 {
			ends = append(ends, end)
		} else {
			wire += hl + int(n)
			if wire > buf {
				wire = buf + 1
			}
			open = !fin
			if fin && wire <= buf {
				ends = append(ends, end)
			}
		}
		pos = end
	}
}

// stream is a byte stream of client frames and the offsets just past the last
// byte of every small message (the bytes whose delivery must ask).
type stream struct {
	b    []byte
	ends []int
}

func (s *stream) add(f []byte, endsSmall bool) {
	s.b = append(s.b, f...)
	if endsSmall {
		s.ends = append(s.ends, len(s.b))
	}
}

// ladderStream holds the ladder's sizes around the boundaries, a fragmented
// small message with a ping between its fragments, fragmented large messages
// (one whose fragments are each under a buffer), empty frames, and a close.
func ladderStream() *stream {
	s := &stream{}
	for _, n := range []int{7, 1024, 4087, 4088, 8184} { // 8184 + 8 = 8192 on the wire: small
		s.add(clientFrame(true, 2, n), true)
	}
	for _, n := range []int{8185, 16384, 65536, 200000} { // over one buffer: never asks
		s.add(clientFrame(true, 2, n), false)
	}
	s.add(clientFrame(true, 1, 0), true)      // an empty text message
	s.add(clientFrame(false, 1, 1000), false) // fragmented, 3 fragments, small in all
	s.add(clientFrame(true, 9, 4), true)      // a ping between the fragments
	s.add(clientFrame(false, 0, 0), false)
	s.add(clientFrame(true, 0, 2000), true)
	s.add(clientFrame(false, 2, 6000), false) // fragmented, large only together
	s.add(clientFrame(true, 0, 3000), false)
	s.add(clientFrame(false, 2, 4000), false) // large in three fragments, each under a buffer
	s.add(clientFrame(false, 0, 4000), false)
	s.add(clientFrame(true, 0, 4000), false)
	s.add(clientFrame(true, 2, 7), true)
	s.add(clientFrame(true, 8, 2), true) // close
	return s
}

// asks feeds s in the pieces given by cuts (ascending offsets) to a fresh
// tracker and returns which pieces asked.
func asks(s []byte, cuts []int) []bool {
	var t WSFrameTracker
	out := make([]bool, 0, len(cuts)+1)
	prev := 0
	for _, c := range append(cuts, len(s)) {
		out = append(out, t.Note(s[prev:c], testBuf))
		prev = c
	}
	return out
}

// want: a piece (prev, c] asks iff a small message ends in it.
func want(ends []int, cuts []int, total int) []bool {
	out := make([]bool, 0, len(cuts)+1)
	prev, i := 0, 0
	for _, c := range append(cuts, total) {
		hit := false
		for i < len(ends) && ends[i] <= c {
			if ends[i] > prev {
				hit = true
			}
			i++
		}
		out = append(out, hit)
		prev = c
	}
	return out
}

func check(t *testing.T, s *stream, cuts []int) {
	t.Helper()
	got, exp := asks(s.b, cuts), want(s.ends, cuts, len(s.b))
	for i := range exp {
		if got[i] != exp[i] {
			t.Fatalf("cuts %v: piece %d asks %v, want %v", cuts, i, got[i], exp[i])
		}
	}
}

// The reference parser agrees with the stream's own bookkeeping.
func TestWSFrameRefParser(t *testing.T) {
	s := ladderStream()
	got := refEnds(s.b, testBuf)
	if len(got) != len(s.ends) {
		t.Fatalf("reference parser found %d small messages, stream says %d", len(got), len(s.ends))
	}
	for i := range got {
		if got[i] != s.ends[i] {
			t.Fatalf("message %d ends at %d, stream says %d", i, got[i], s.ends[i])
		}
	}
}

// Every way to cut the stream in two, every one-byte chunking, and many random
// chunkings give exactly the deliveries that complete a small message.
func TestWSFrameTrackerSplitPoints(t *testing.T) {
	s := ladderStream()
	check(t, s, nil)
	for c := 1; c < len(s.b); c++ {
		check(t, s, []int{c})
	}
	ones := make([]int, 0, len(s.b))
	for c := 1; c < len(s.b); c++ {
		ones = append(ones, c)
	}
	check(t, s, ones)
	r := rand.New(rand.NewPCG(1, 2))
	for range 2000 {
		var cuts []int
		for c := r.IntN(9000) + 1; c < len(s.b); c += r.IntN(9000) + 1 {
			cuts = append(cuts, c)
		}
		check(t, s, cuts)
	}
}

// The reads of the ladder as the engines take them in whole arrival: one
// delivery per frame up to a buffer, 8192-byte deliveries and a tail above it.
func TestWSFrameTrackerLadderReads(t *testing.T) {
	for _, c := range []struct {
		payload int
		asks    bool
	}{{7, true}, {1024, true}, {4087, true}, {4088, true}, {8184, true}, {8185, false}, {16384, false}, {65536, false}, {1 << 20, false}} {
		var tr WSFrameTracker
		f := clientFrame(true, 2, c.payload)
		for range 3 { // three messages: the state carries from one to the next
			var got []bool
			for p := 0; p < len(f); p += testBuf {
				got = append(got, tr.Note(f[p:min(p+testBuf, len(f))], testBuf))
			}
			for i, a := range got {
				last := i == len(got)-1
				if a != (last && c.asks) {
					t.Fatalf("payload %d: read %d of %d asks %v", c.payload, i+1, len(got), a)
				}
			}
		}
		// A small frame after it asks.
		if !tr.Note(clientFrame(true, 2, 7), testBuf) {
			t.Fatalf("payload %d: the small frame after it does not ask", c.payload)
		}
	}
	// A frame cut by the kernel: no ask until it is complete.
	var tr WSFrameTracker
	f := clientFrame(true, 2, 4087)
	if tr.Note(f[:1448], testBuf) || tr.Note(f[1448:2896], testBuf) || !tr.Note(f[2896:], testBuf) {
		t.Fatal("a 4087-byte frame cut in three must ask on its last piece only")
	}
	// Two small frames in one read ask once (the loop's flag is one bool).
	two := append(clientFrame(true, 2, 7), clientFrame(true, 2, 7)...)
	if !tr.Note(two, testBuf) {
		t.Fatal("two small frames in one read must ask")
	}
	// A message over a buffer sent as fragments that are each under one never asks.
	var fr WSFrameTracker
	for i, f := range [][]byte{clientFrame(false, 2, 5000), clientFrame(false, 0, 5000), clientFrame(true, 0, 5000)} {
		if fr.Note(f, testBuf) {
			t.Fatalf("fragment %d of a 15000-byte message asked", i)
		}
	}
	// A huge frame is skipped by its length: it takes two calls whatever it holds.
	var huge WSFrameTracker
	h := []byte{0x82, 0x80 | 127, 0x40, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0} // 2^62 bytes
	if huge.Note(h, testBuf) || huge.Note(make([]byte, 1<<16), testBuf) || huge.IsOff() {
		t.Fatal("a 2^62-byte frame must be skipped without asking")
	}
}

// A delivery that completes a small message and starts the next frame asks; a
// delivery that only starts a frame does not.
func TestWSFrameTrackerDeliveryRule(t *testing.T) {
	var tr WSFrameTracker
	f := clientFrame(true, 2, 4088)
	if tr.Note(append(clientFrame(true, 2, 7), f[:100]...), testBuf) != true {
		t.Fatal("a small message and the start of the next must ask")
	}
	if tr.Note(f[100:2000], testBuf) {
		t.Fatal("the middle of a frame must not ask")
	}
	if !tr.Note(f[2000:], testBuf) {
		t.Fatal("the completing piece must ask")
	}
	// A header split over deliveries, then the payload.
	g := clientFrame(true, 2, 300)
	if tr.Note(g[:1], testBuf) || tr.Note(g[1:3], testBuf) || tr.Note(g[3:7], testBuf) || tr.Note(g[7:100], testBuf) || !tr.Note(g[100:], testBuf) {
		t.Fatal("a frame with its header split must ask on its last piece only")
	}
}

// Bytes that are not client frames switch the tracker off, for good.
func TestWSFrameTrackerOff(t *testing.T) {
	bad := map[string][]byte{
		"unmasked":               {0x82, 0x01, 'x'},
		"RSV2":                   {0x82 | 0x20, 0x81, 0, 0, 0, 0, 'x'},
		"opcode 3":               {0x83, 0x81, 0, 0, 0, 0, 'x'},
		"opcode 11":              {0x8b, 0x80, 0, 0, 0, 0},
		"fragmented ping":        {0x09, 0x80, 0, 0, 0, 0},
		"ping of 126":            {0x89, 0x80 | 126, 0, 126, 0, 0, 0, 0},
		"length top bit":         {0x82, 0x80 | 127, 0x80, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0},
		"continuation, no start": clientFrame(true, 0, 3),
		"new message inside one": append(clientFrame(false, 2, 3), clientFrame(true, 2, 3)...),
	}
	for name, b := range bad {
		var tr WSFrameTracker
		tr.Note(b, testBuf)
		if !tr.IsOff() {
			t.Fatalf("%s: tracker still on", name)
		}
		if tr.Note(clientFrame(true, 2, 7), testBuf) {
			t.Fatalf("%s: an off tracker asked", name)
		}
	}
	// RSV1 (permessage-deflate) is a valid frame.
	var tr WSFrameTracker
	f := clientFrame(true, 2, 7)
	f[0] |= 0x40
	if !tr.Note(f, testBuf) || tr.IsOff() {
		t.Fatal("an RSV1 frame must be tracked")
	}
	tr.Off()
	if tr.Note(clientFrame(true, 2, 7), testBuf) {
		t.Fatal("Off must stop the asks")
	}
}

// Any bytes, any chunking: no panic, no loop, and the asks match a reference
// parser: a delivery asks exactly when a small message ends in it, for a random
// chunking of the bytes and for the one-byte feed of the same bytes.
func FuzzWSFrameTracker(f *testing.F) {
	f.Add(clientFrame(true, 2, 300), uint64(1))
	f.Add(append(clientFrame(true, 2, 7), clientFrame(false, 1, 20)...), uint64(2))
	f.Add(append(append(clientFrame(false, 2, 50), clientFrame(true, 9, 4)...), clientFrame(true, 0, 9)...), uint64(5))
	f.Add([]byte{0x82, 0x80 | 127, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0}, uint64(3))
	f.Add([]byte{0x82, 0x80 | 127, 0x40, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 2, 3}, uint64(4)) // 2^62 bytes
	f.Fuzz(func(t *testing.T, b []byte, seed uint64) {
		ends := refEnds(b, testBuf)
		ones := make([]int, 0, len(b))
		for c := 1; c < len(b); c++ {
			ones = append(ones, c)
		}
		r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
		var cuts []int
		for c := r.IntN(64) + 1; c < len(b); c += r.IntN(64) + 1 {
			cuts = append(cuts, c)
		}
		for _, cs := range [][]int{cuts, ones} {
			got, exp := asks(b, cs), want(ends, cs, len(b))
			for i := range exp {
				if got[i] != exp[i] {
					t.Fatalf("cuts %v: piece %d asks %v, the reference parser says %v", cs, i, got[i], exp[i])
				}
			}
		}
	})
}

// The same comparison against the reference parser with a 64-byte buffer, so
// that fuzz inputs (a few hundred bytes) reach the branch of messages larger
// than one buffer, fragmented messages and the control frames between their
// fragments. The decisions must match for a random chunking and for the
// one-byte feed.
func FuzzWSFrameTrackerSmallBuffer(f *testing.F) {
	f.Add(append(append(clientFrame(false, 2, 50), clientFrame(true, 9, 4)...), clientFrame(true, 0, 30)...), uint64(1))
	f.Add(append(append(clientFrame(false, 2, 20), clientFrame(true, 9, 4)...), clientFrame(true, 0, 20)...), uint64(2))
	f.Add(append(clientFrame(true, 2, 58), clientFrame(true, 2, 59)...), uint64(3)) // 64 and 65 bytes on the wire
	f.Fuzz(func(t *testing.T, b []byte, seed uint64) {
		const buf = 64
		ends := refEnds(b, buf)
		ones := make([]int, 0, len(b))
		for c := 1; c < len(b); c++ {
			ones = append(ones, c)
		}
		r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
		var cuts []int
		for c := r.IntN(16) + 1; c < len(b); c += r.IntN(16) + 1 {
			cuts = append(cuts, c)
		}
		for _, cs := range [][]int{cuts, ones} {
			var tr WSFrameTracker
			prev := 0
			var got []bool
			for _, c := range append(append([]int(nil), cs...), len(b)) {
				got = append(got, tr.Note(b[prev:c], buf))
				prev = c
			}
			exp := want(ends, cs, len(b))
			for i := range exp {
				if got[i] != exp[i] {
					t.Fatalf("cuts %v: piece %d asks %v, the reference parser says %v", cs, i, got[i], exp[i])
				}
			}
		}
	})
}

// A message larger than a buffer sent as two fragments of 5000 bytes with a
// ping between them: only the ping asks. A control frame between the
// fragments must not reset the wire size of the message.
func TestWSFrameTrackerLargeFragmentedWithPing(t *testing.T) {
	var tr WSFrameTracker
	for i, f := range [][]byte{clientFrame(false, 2, 5000), clientFrame(true, 9, 4), clientFrame(true, 0, 5000)} {
		if got, want := tr.Note(f, testBuf), i == 1; got != want {
			t.Fatalf("piece %d asks %v, want %v", i, got, want)
		}
	}
	// A small fragmented message with a ping between its fragments: the ping
	// asks and so does the message at its last fragment.
	for i, f := range [][]byte{clientFrame(false, 1, 1000), clientFrame(true, 9, 4), clientFrame(true, 0, 1000)} {
		if got, want := tr.Note(f, testBuf), i > 0; got != want {
			t.Fatalf("small message, piece %d asks %v, want %v", i, got, want)
		}
	}
}

// The cost per delivery: a 7-byte frame (header parsed) and an 8 KiB read in
// the middle of a large frame (skipped).
func BenchmarkWSFrameTracker(b *testing.B) {
	small := clientFrame(true, 2, 7)
	b.Run("7B-frame", func(b *testing.B) {
		var tr WSFrameTracker
		for b.Loop() {
			tr.Note(small, testBuf)
		}
	})
	// The header of a frame that never ends (2^40 bytes).
	big := []byte{0x82, 0x80 | 127, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	b.Run("8KiB-inside-a-frame", func(b *testing.B) {
		var tr WSFrameTracker
		tr.Note(big, testBuf)
		chunk := make([]byte, testBuf)
		for b.Loop() {
			tr.Note(chunk, testBuf)
		}
	})
}
