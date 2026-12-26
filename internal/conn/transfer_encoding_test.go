package conn

import (
	"slices"
	"strings"
	"testing"
)

// A head written with the writer's Content-Length sends no Transfer-Encoding,
// however the handler spelt it, and every other field as it was.
func TestWholeHeadHasNoTransferEncoding(t *testing.T) {
	own, ct := [2]string{"content-length", "2"}, [2]string{"content-type", "text/plain"}
	other := [2]string{"x-a", "application/json"}
	long := [2]string{strings.Repeat("a", 42), "1"} // shares its bit with "connection"
	for name, headers := range map[string][][2]string{
		"alone":                 {{"transfer-encoding", "chunked"}},
		"capitals":              {ct, own, {"Transfer-Encoding", "chunked"}},
		"upper":                 {ct, own, {"TRANSFER-ENCODING", "gzip"}},
		"twice":                 {{"transfer-encoding", "chunked"}, ct, own, {"Transfer-Encoding", "gzip"}},
		"before the length":     {{"transfer-encoding", "chunked"}, own},
		"another field kept":    {other, own, {"Transfer-Encoding", "chunked"}},
		"with a capital length": {ct, own, {"Transfer-Encoding", "chunked"}, {"Content-Length", "9"}},
		"with a close":          {ct, own, {"Connection", "close"}, {"Transfer-Encoding", "chunked"}, long},
	} {
		for _, status := range []int{200, 404, 204, 304} {
			for _, file := range []bool{false, true} {
				var out []byte
				a := &h1ResponseAdapter{keepAlive: true}
				a.write = func(b []byte) { out = append(out, b...) }
				in := slices.Clone(headers)
				if file {
					out = a.appendFileResponseHead(nil, status, in, 2)
				} else if err := a.WriteResponse(nil, status, in, []byte("ok")); err != nil {
					t.Fatal(err)
				}
				head, _, _ := strings.Cut(string(out), "\r\n\r\n")
				head += "\r\n"
				if strings.Contains(strings.ToLower(head), "\r\ntransfer-encoding:") {
					t.Errorf("%s, %d, file %v: a transfer-encoding in %q", name, status, file, head)
				}
				if got := fieldValues(head, "content-length"); len(got) > 1 {
					t.Errorf("%s, %d, file %v: content-length %q in %q", name, status, file, got, head)
				}
				for _, h := range headers {
					if (h == other || h == long) && !strings.Contains(head, "\r\n"+h[0]+": "+h[1]+"\r\n") {
						t.Errorf("%s, %d, file %v: %s is missing from %q", name, status, file, h[0], head)
					}
				}
				if !slices.Equal(in, headers) {
					t.Errorf("%s: the caller's list changed: %q", name, in)
				}
			}
		}
	}
}
