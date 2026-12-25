package celeris

import (
	"context"
	"strings"
	"testing"

	"github.com/goceleris/celeris/internal/conn"
)

// celeris#1770, engine-free (conn.ProcessH1 with an in-process H1State, the native
// HTTP/1 adapter, no socket): a second final head on a StreamWriter sends nothing and
// returns nil; 103 then 200 sends both; a 103 after the final head sends nothing.
// Passes on the fix; on main the second head's bytes are in the output.
func TestSecondHeadNativeH1Rig1770(t *testing.T) {
	cases := []struct {
		kind  string
		heads int
		bad   string
	}{
		{"final", 1, "x-second"},
		{"interim", 2, ""},
		{"late", 1, "x-late"},
	}
	for _, tc := range cases {
		t.Run(tc.kind, func(t *testing.T) {
			srv := New(Config{})
			var rets []error
			srv.GET("/sh", func(c *Context) error {
				sw := c.StreamWriter()
				switch tc.kind {
				case "final":
					rets = append(rets, sw.WriteHeader(200, [][2]string{{"x-first", "1"}}), sw.WriteHeader(201, [][2]string{{"x-second", "2"}}))
				case "interim":
					rets = append(rets, sw.WriteHeader(103, [][2]string{{"link", "</a.css>"}}), sw.WriteHeader(200, [][2]string{{"x-first", "1"}}))
				case "late":
					rets = append(rets, sw.WriteHeader(200, [][2]string{{"x-first", "1"}}), sw.WriteHeader(103, [][2]string{{"x-late", "3"}}))
				}
				_, _ = sw.Write([]byte("body"))
				return sw.Close()
			})
			adapter := &routerAdapter{server: srv}
			state := conn.NewH1State()
			var out []byte
			if err := conn.ProcessH1(context.Background(), []byte("GET /sh HTTP/1.1\r\nHost: x\r\n\r\n"), state, adapter, func(b []byte) { out = append(out, b...) }); err != nil {
				t.Fatalf("ProcessH1: %v", err)
			}
			raw := string(out)
			if n := strings.Count(raw, "HTTP/1.1 "); n != tc.heads {
				t.Errorf("%d status lines, want %d: %q", n, tc.heads, raw)
			}
			if tc.bad != "" && strings.Contains(strings.ToLower(raw), tc.bad) {
				t.Errorf("%s is on the wire: %q", tc.bad, raw)
			}
			for i, err := range rets {
				if err != nil {
					t.Errorf("WriteHeader #%d returned %v, want nil", i+1, err)
				}
			}
			if !strings.Contains(raw, "4\r\nbody\r\n0\r\n\r\n") {
				t.Errorf("the chunked body is malformed: %q", raw)
			}
		})
	}
}
