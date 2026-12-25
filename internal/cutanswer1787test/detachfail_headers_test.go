package cutanswer1787test

import (
	"errors"
	"net/http"
	"strconv"
	"testing"

	"github.com/goceleris/celeris"
)

// failWithType sets the type and length of the answer it meant to send,
// detaches and fails (celeris#1811).
func failWithType(c *celeris.Context) error {
	c.SetHeader("content-type", "application/json")
	c.SetHeader("content-length", "5000")
	c.SetHeader("x-kept", "1")
	done := c.Detach()
	go done()
	return errors.New("boom")
}

func checkOwnFraming(t *testing.T, a answer) {
	t.Helper()
	if a.err != nil || a.resp == nil {
		t.Fatalf("no whole response: %v", a.err)
	}
	h := a.resp.Header
	// The native engines send no content-length on this answer over HTTP/2:
	// none or the right one there, exactly one over HTTP/1.1.
	lengths := h.Values("Content-Length")
	badLength := len(lengths) > 1 || len(lengths) == 1 && lengths[0] != strconv.Itoa(len(a.body)) ||
		a.resp.ProtoMajor == 1 && len(lengths) != 1
	if a.resp.StatusCode != http.StatusInternalServerError || a.body != "Internal Server Error" ||
		len(h.Values("Content-Type")) != 1 || h.Get("Content-Type") != "text/plain" ||
		badLength || h.Get("X-Kept") != "1" {
		t.Errorf("status %d, body %q, headers %v", a.resp.StatusCode, a.body, h)
	}
}

// TestDetachedFailureSendsItsOwnTypeAndLength: the default error answer of a
// detached request carries neither the handler's content-type nor its
// content-length, and keeps the other headers.
func TestDetachedFailureSendsItsOwnTypeAndLength(t *testing.T) {
	for _, c := range cells(t) {
		t.Run(c.name, func(t *testing.T) {
			addr := startServer(t, c, func(add func(string, celeris.HandlerFunc), _ *celeris.Server) {
				add("own", failWithType)
			})
			for _, proto := range protocols {
				for _, mode := range []string{"inline", "async"} {
					t.Run(proto+"/"+mode, func(t *testing.T) {
						checkOwnFraming(t, fetch(t, proto, "GET", "http://"+addr+"/"+mode+"/own"))
					})
				}
			}
		})
	}
}

// TestToHandlerDetachedFailureSendsItsOwnTypeAndLength is the same through
// ToHandler.
func TestToHandlerDetachedFailureSendsItsOwnTypeAndLength(t *testing.T) {
	mux := http.NewServeMux()
	mux.Handle("/own", celeris.ToHandler(failWithType))
	base := serveToHandler(t, mux)
	for _, proto := range protocols {
		t.Run(proto, func(t *testing.T) {
			checkOwnFraming(t, fetch(t, proto, "GET", base+"/own"))
		})
	}
}
