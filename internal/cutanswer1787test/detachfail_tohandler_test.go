package cutanswer1787test

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/goceleris/celeris"
)

// The same through celeris.ToHandler, which ends a detached request after done:
// under a net/http server and into a ResponseRecorder.

// toHandlerFailKinds: ToHandler runs one handler, so there is no middleware
// (recovery) in front of it.
var toHandlerFailKinds = []string{"err", "http503", "http404", "panic"}

func toHandlerFailMux() *http.ServeMux {
	mux := http.NewServeMux()
	for _, kind := range toHandlerFailKinds {
		mux.Handle("/"+kind+"/plain", celeris.ToHandler(failPlain(kind)))
		for _, shape := range detachShapes {
			mux.Handle("/"+kind+"/"+shape, celeris.ToHandler(failDetached(kind, shape)))
		}
	}
	for _, k := range otherCases {
		mux.Handle("/other/"+k.name, celeris.ToHandler(k.h))
	}
	return mux
}

// TestToHandlerDetachedFailureIsAnswered: ToHandler's default error answer. It
// is compared with the same error without Detach, except for a panic, which
// ToHandler answers with a bare 500 there.
func TestToHandlerDetachedFailureIsAnswered(t *testing.T) {
	base := serveToHandler(t, toHandlerFailMux())
	for _, proto := range protocols {
		for _, kind := range toHandlerFailKinds {
			for _, method := range []string{"GET", "HEAD"} {
				want := fetch(t, proto, method, base+"/"+kind+"/plain")
				for _, shape := range detachShapes {
					t.Run(proto+"/"+kind+"/"+shape+"/"+method, func(t *testing.T) {
						a := fetch(t, proto, method, base+"/"+kind+"/"+shape)
						checkFailed(t, a, method, kind)
						if kind != "panic" {
							sameAnswer(t, a, want)
						}
					})
				}
			}
		}
		for _, k := range otherCases {
			t.Run(proto+"/other/"+k.name, func(t *testing.T) {
				want := k.std
				// ServeHTTP waits for done, so the goroutine's write
				// stands, as on native HTTP/1.1.
				if k.name == "late-write" {
					want = k.native
				}
				a := fetch(t, proto, "GET", base+"/other/"+k.name)
				if a.err != nil || a.resp.StatusCode != want.status || a.body != want.body {
					var status int
					if a.resp != nil {
						status = a.resp.StatusCode
					}
					t.Errorf("status %d, body %q, err %v, want a whole %d, %q", status, a.body, a.err, want.status, want.body)
				}
			})
		}
	}
}

// TestToHandlerDetachedFailureRecorder: with no server in the request's context
// the answer is the same.
func TestToHandlerDetachedFailureRecorder(t *testing.T) {
	mux := toHandlerFailMux()
	for _, kind := range toHandlerFailKinds {
		for _, shape := range detachShapes {
			t.Run(kind+"/"+shape, func(t *testing.T) {
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, httptest.NewRequest("GET", "/"+kind+"/"+shape, nil))
				checkFailed(t, answer{resp: rec.Result(), body: rec.Body.String()}, "GET", kind)
			})
		}
	}
}
