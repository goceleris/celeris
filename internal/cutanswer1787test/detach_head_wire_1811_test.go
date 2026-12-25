package cutanswer1787test

import (
	"strings"
	"testing"

	"github.com/goceleris/celeris"
)

// TestDetachedEmptyAnswerHeadIsTheWires: whether the empty answer of a detached
// request without a StreamWriter is a HEAD's is decided by the request on the
// wire, not by a method a middleware set (celeris#1811).
func TestDetachedEmptyAnswerHeadIsTheWires(t *testing.T) {
	for _, c := range cells(t) {
		t.Run(c.name, func(t *testing.T) {
			addr := startServer(t, c, func(add func(string, celeris.HandlerFunc), s *celeris.Server) {
				s.Pre(func(c *celeris.Context) error {
					if strings.HasSuffix(c.Path(), "/get-as-head") {
						c.SetMethod("HEAD")
					} else if strings.HasSuffix(c.Path(), "/head-as-get") {
						c.SetMethod("GET")
					}
					return c.Next()
				})
				h := func(c *celeris.Context) error {
					c.SetHeader("content-length", "100000")
					done := c.Detach()
					go done()
					return nil
				}
				add("get-as-head", h)
				add("head-as-get", h)
			})
			for _, mode := range []string{"inline", "async"} {
				for _, tc := range []struct{ method, path, want string }{
					{"GET", "/get-as-head", "content-length: 0"},
					{"HEAD", "/head-as-get", "content-length: 100000"},
				} {
					t.Run(mode+tc.path, func(t *testing.T) {
						got := rawExchange(t, addr, tc.method+" /"+mode+tc.path+" HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
						head, body, ok := strings.Cut(got, "\r\n\r\n")
						if !ok || body != "" || !strings.Contains(strings.ToLower(head)+"\r\n", "\r\n"+tc.want+"\r\n") {
							t.Errorf("%s: want %q and no body, got %q", tc.method, tc.want, got)
						}
					})
				}
			}
		})
	}
}
