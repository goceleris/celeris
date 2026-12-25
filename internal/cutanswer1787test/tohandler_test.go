package cutanswer1787test

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goceleris/celeris"
)

// The same two answers through celeris.ToHandler, inside a net/http server of
// the caller's own and into a ResponseRecorder.

// serveToHandler serves every case's handler under /<name> on a net/http server
// that speaks HTTP/1.1 and HTTP/2 cleartext.
func serveToHandler(t *testing.T, mux *http.ServeMux) string {
	t.Helper()
	var p http.Protocols
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	srv := &http.Server{Handler: mux, Protocols: &p}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return "http://" + ln.Addr().String()
}

func toHandlerMux() *http.ServeMux {
	mux := http.NewServeMux()
	for _, k := range cutCases {
		mux.Handle("/cut/"+k.name, celeris.ToHandler(k.h))
	}
	for _, k := range wholeCases {
		mux.Handle("/whole/"+k.name, celeris.ToHandler(k.h))
	}
	for _, k := range emptyCases {
		mux.Handle("/empty/"+k.name, celeris.ToHandler(k.h))
	}
	// A handler above ToHandler that answers when the celeris handler did not.
	mux.HandleFunc("/fallback", func(w http.ResponseWriter, r *http.Request) {
		celeris.ToHandler(emptyCases[0].h).ServeHTTP(w, r)
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte("fallback"))
	})
	return mux
}

// TestToHandlerCutResponseIsNotWhole1787: under a server, a ToHandler request
// whose handler failed after its response began, without a Close, is aborted.
func TestToHandlerCutResponseIsNotWhole1787(t *testing.T) {
	base := serveToHandler(t, toHandlerMux())
	for _, proto := range protocols {
		for _, k := range cutCases {
			if k.name == "error-after-1xx-and-write" && proto == "h2c" {
				continue
			}
			t.Run(proto+"/"+k.name, func(t *testing.T) {
				a := fetch(t, proto, "GET", base+"/cut/"+k.name)
				if a.err == nil {
					t.Fatalf("a cut response was taken for a whole one: status %d, body %q", a.resp.StatusCode, a.body)
				}
				if a.resp == nil || a.resp.StatusCode != 200 || a.body != "part" {
					t.Errorf("before the cut: %+v, want 200, %q", a, "part")
				}
			})
		}
		for _, k := range wholeCases {
			t.Run(proto+"/"+k.name, func(t *testing.T) {
				a := fetch(t, proto, "GET", base+"/whole/"+k.name)
				if a.err != nil || a.resp.StatusCode != k.status || a.body != k.body {
					t.Errorf("got %+v, want a whole %d, %q", a, k.status, k.body)
				}
			})
		}
	}
}

// TestToHandlerEmptyAnswerCarriesHeaders1788: under a server, the empty 200 of
// a handler that sent nothing carries the headers it set.
func TestToHandlerEmptyAnswerCarriesHeaders1788(t *testing.T) {
	base := serveToHandler(t, toHandlerMux())
	for _, proto := range protocols {
		for _, k := range emptyCases {
			for _, method := range []string{"GET", "HEAD"} {
				t.Run(proto+"/"+k.name+"/"+method, func(t *testing.T) {
					length := "0"
					if method == "HEAD" && strings.HasSuffix(k.name, "declared-length") {
						length = "10"
					}
					checkEmpty(t, fetch(t, proto, method, base+"/empty/"+k.name), method, length, k.after)
				})
			}
		}
		t.Run(proto+"/fallback-above", func(t *testing.T) {
			a := fetch(t, proto, "GET", base+"/fallback")
			if a.err != nil || a.resp.StatusCode != 404 || a.body != "fallback" || a.resp.Header.Get("X-Set") != "v" {
				t.Errorf("a handler above could not answer: %+v", a)
			}
		})
	}
}

// TestToHandlerRecorder1787: with no server in the request's context, as with
// an httptest.ResponseRecorder, ToHandler never panics, and the empty answer's
// headers are there.
func TestToHandlerRecorder1787(t *testing.T) {
	mux := toHandlerMux()
	serve := func(t *testing.T, path string) *http.Response {
		t.Helper()
		rec := httptest.NewRecorder()
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("ToHandler panicked into a ResponseRecorder: %v", r)
				}
			}()
			mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		}()
		return rec.Result()
	}
	for _, k := range cutCases {
		t.Run(k.name, func(t *testing.T) {
			res := serve(t, "/cut/"+k.name)
			// (A recorder keeps the first status it is given, a 1xx too.)
			if b, _ := io.ReadAll(res.Body); !strings.Contains(string(b), "part") {
				t.Errorf("status %d, body %q", res.StatusCode, b)
			}
		})
	}
	for _, k := range emptyCases {
		// A recorder keeps the first status and headers it is given: the 1xx.
		if k.interim {
			continue
		}
		t.Run(k.name, func(t *testing.T) {
			res := serve(t, "/empty/"+k.name)
			if res.StatusCode != 200 || res.Header.Get("X-Set") != "v" || len(res.Header.Values("Set-Cookie")) != 1 {
				t.Errorf("status %d, headers %v", res.StatusCode, res.Header)
			}
		})
	}
}
