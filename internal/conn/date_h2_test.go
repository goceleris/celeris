package conn

import (
	"bytes"
	"strings"
	"testing"

	"golang.org/x/net/http2/hpack"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// An interim head carries no date; the final head after it carries one.
func TestH2InterimHeadHasNoDate(t *testing.T) {
	a := &h2ResponseAdapter{writeQueue: &h2ShardedQueue{}, maxFrameSize: 16384}
	s := stream.NewStream(1)
	for _, status := range []int{103, 200} {
		if err := a.WriteHeader(s, status, [][2]string{{"x-a", "1"}}); err != nil {
			t.Fatal(err)
		}
	}
	var out []byte
	a.writeQueue.DrainTo(func(b []byte) { out = append(out, b...) })
	dec := hpack.NewDecoder(4096, nil)
	var dates []int
	for len(out) >= 9 {
		n := int(out[0])<<16 | int(out[1])<<8 | int(out[2])
		fields, err := dec.DecodeFull(out[9 : 9+n])
		if err != nil {
			t.Fatal(err)
		}
		count := 0
		for _, f := range fields {
			if f.Name == "date" {
				count++
			}
		}
		dates = append(dates, count)
		out = out[9+n:]
	}
	if len(dates) != 2 || dates[0] != 0 || dates[1] != 1 {
		t.Fatalf("date fields per head %v, want [0 1]", dates)
	}
}

// The writers of a whole response: the queued one serves async routes and
// over-budget streams, the inline one the rest. A final head has one date, a 1xx
// none; a status under 100 goes out as 500 and has one.
func TestH2WholeResponseDates(t *testing.T) {
	two := [][2]string{{"content-type", "application/json"}, {"content-length", "2"}}
	more := append([][2]string{{"x-a", "1"}}, two...)
	for _, c := range []struct {
		name    string
		status  int
		headers [][2]string
		dates   int
		wire    string
	}{
		{"200, the pre-encoded head", 200, two, 1, "200"},
		{"200, encoded", 200, more, 1, "200"},
		{"404", 404, two, 1, "404"},
		{"200, own date", 200, append([][2]string{{"date", "Sat, 26 Dec 2026 00:00:00 GMT"}}, two...), 1, "200"},
		{"200, own Date", 200, append([][2]string{{"Date", "Sat, 26 Dec 2026 00:00:00 GMT"}}, two...), 1, "200"},
		{"100", 100, nil, 0, "100"},
		{"103", 103, more, 0, "103"},
		{"199", 199, nil, 0, "199"},
		{"0", 0, two, 1, "500"},
	} {
		for _, inline := range []bool{false, true} {
			var out []byte
			s := stream.NewStream(1)
			if inline {
				a := &h2InlineResponseAdapter{outBuf: &bytes.Buffer{}, maxFrameSize: 16384}
				if err := a.WriteResponse(s, c.status, c.headers, nil); err != nil {
					t.Fatal(err)
				}
				out = a.outBuf.Bytes()
			} else {
				a := &h2ResponseAdapter{writeQueue: &h2ShardedQueue{}, maxFrameSize: 16384}
				if err := a.WriteResponse(s, c.status, c.headers, nil); err != nil {
					t.Fatal(err)
				}
				a.writeQueue.DrainTo(func(b []byte) { out = append(out, b...) })
			}
			n := int(out[0])<<16 | int(out[1])<<8 | int(out[2])
			fields, err := hpack.NewDecoder(4096, nil).DecodeFull(out[9 : 9+n])
			if err != nil {
				t.Fatal(err)
			}
			dates, status := 0, ""
			for _, f := range fields {
				if strings.EqualFold(f.Name, "date") {
					dates++
				} else if f.Name == ":status" {
					status = f.Value
				}
			}
			if dates != c.dates || status != c.wire {
				t.Errorf("%s, inline %v: status %s with %d date fields, want %s with %d", c.name, inline, status, dates, c.wire, c.dates)
			}
		}
	}
}
