package conn

import (
	"slices"
	"testing"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// oneFraming gives what NamesTwice with OneOfEach gave, for any list
// (celeris#1811).
func TestOneFraming1811(t *testing.T) {
	ct, cl := [2]string{"content-type", "text/plain"}, [2]string{"content-length", "2"}
	names := []string{"content-type", "Content-Type", "CONTENT-LENGTH", "content-length", "x-request-id", "cache-status", "x-a", "content-rangx", ""}
	lists := [][][2]string{}
	for _, a := range names {
		for _, b := range names {
			for _, c := range names {
				lists = append(lists, [][2]string{{a, "1"}, {b, "2"}, {c, "3"}})
			}
			lists = append(lists, [][2]string{ct, cl, {a, "1"}}, [][2]string{ct, cl, {a, "1"}, {b, "2"}})
		}
	}
	for _, l := range lists {
		for _, head := range []bool{false, true} {
			want := l
			if stream.NamesTwice(l) {
				want = stream.OneOfEach(l, head)
			}
			if got := oneFraming(l, head); !slices.Equal(got, want) {
				t.Fatalf("oneFraming(%q, %v) = %q, want %q", l, head, got, want)
			}
		}
	}
}
