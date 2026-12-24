package conn

import (
	"math/rand"
	"strings"
	"testing"
)

// celeris#1777: hasUpperASCII (a word at a time) agrees with the byte loop for every
// byte value in every lane, for random strings, and for lengths 0 to 40 with an
// upper-case byte at every position.

func hasUpperRef(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			return true
		}
	}
	return false
}

func TestUpperWordsEveryByteEveryLane1777(t *testing.T) {
	for lane := range 8 {
		for b := range 256 {
			var buf [8]byte
			for i := range buf {
				buf[i] = 'a'
			}
			buf[lane] = byte(b)
			s := string(buf[:])
			want := b >= 'A' && b <= 'Z'
			var w uint64
			for i := range 8 {
				w |= uint64(buf[i]) << (8 * i)
			}
			if got := upperWord64(w); got != want {
				t.Fatalf("upperWord64: byte %#x in lane %d: got %v, want %v", b, lane, got, want)
			}
			if got := hasUpperASCII(s); got != want {
				t.Fatalf("hasUpperASCII(%q): got %v, want %v", s, got, want)
			}
		}
	}
	for lane := range 4 {
		for b := range 256 {
			var w uint32
			for i := range 4 {
				c := byte('z')
				if i == lane {
					c = byte(b)
				}
				w |= uint32(c) << (8 * i)
			}
			if got, want := upperWord32(w), b >= 'A' && b <= 'Z'; got != want {
				t.Fatalf("upperWord32: byte %#x in lane %d: got %v, want %v", b, lane, got, want)
			}
		}
	}
}

// Neighbours that carry: bytes with the high bit, 0x7f, 0x5a/0x5b, 0x40/0x41, in every
// pairing of two lanes.
func TestUpperWordsNeighbours1777(t *testing.T) {
	special := []byte{0x00, 0x20, 0x3f, 0x40, 0x41, 0x5a, 0x5b, 0x60, 0x61, 0x7a, 0x7f, 0x80, 0xc1, 0xdb, 0xff, '-', '0', '9'}
	for l1 := range 8 {
		for l2 := range 8 {
			if l1 == l2 {
				continue
			}
			for _, b1 := range special {
				for _, b2 := range special {
					buf := []byte("abcdefgh")
					buf[l1], buf[l2] = b1, b2
					if got, want := hasUpperASCII(string(buf)), hasUpperRef(string(buf)); got != want {
						t.Fatalf("%q: got %v, want %v", buf, got, want)
					}
				}
			}
		}
	}
}

func TestHasUpperASCIILengthsAndRandom1777(t *testing.T) {
	for n := 0; n <= 40; n++ {
		lower := strings.Repeat("a", n)
		if hasUpperASCII(lower) {
			t.Errorf("length %d all lowercase: reported upper-case", n)
		}
		for pos := range n {
			b := []byte(lower)
			b[pos] = 'Q'
			if !hasUpperASCII(string(b)) {
				t.Errorf("length %d, 'Q' at %d: not found", n, pos)
			}
		}
	}
	r := rand.New(rand.NewSource(1777))
	for range 200000 {
		n := r.Intn(41)
		b := make([]byte, n)
		for i := range b {
			switch r.Intn(4) {
			case 0:
				b[i] = byte(r.Intn(256))
			case 1:
				b[i] = byte('A' + r.Intn(26))
			default:
				b[i] = byte('a' + r.Intn(26))
			}
		}
		// mostly strings with no upper-case byte, to exercise the false side
		if r.Intn(2) == 0 {
			for i := range b {
				if b[i] >= 'A' && b[i] <= 'Z' {
					b[i] += 'a' - 'A'
				}
			}
		}
		s := string(b)
		if got, want := hasUpperASCII(s), hasUpperRef(s); got != want {
			t.Fatalf("%q: got %v, want %v", s, got, want)
		}
	}
}
