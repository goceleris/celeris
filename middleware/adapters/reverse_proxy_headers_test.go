package adapters

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/internal/testutil"
)

// Through ReverseProxy a backend header replaces a middleware header of the
// same name (the rule celeris.Adapt follows), Set-Cookie is still appended, and
// removing the backend's header in WithModifyResponse keeps the middleware's.
func TestReverseProxyBackendHeaderReplacesMiddlewareHeader(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "https://backend.example")
		w.Header().Set("X-Request-Id", "backend-id")
		http.SetCookie(w, &http.Cookie{Name: "b", Value: "1", Path: "/"})
		_, _ = w.Write([]byte("from-backend"))
	}))
	defer backend.Close()
	target, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	gateway := func(c *celeris.Context) error {
		c.SetHeader("access-control-allow-origin", "https://gateway.example")
		c.SetHeader("x-request-id", "gateway-id")
		c.AddHeader("set-cookie", "g=1; Path=/")
		return c.Next()
	}
	lines := func(h celeris.HandlerFunc, name string) []string {
		t.Helper()
		rec, err := testutil.RunChain(t, []celeris.HandlerFunc{gateway, h}, "GET", "/")
		testutil.AssertNoError(t, err)
		var got []string
		for _, kv := range rec.Headers {
			if kv[0] == name {
				got = append(got, kv[1])
			}
		}
		return got
	}
	check := func(h celeris.HandlerFunc, name string, want ...string) {
		t.Helper()
		if got := lines(h, name); !slices.Equal(got, want) {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}

	// Default: the backend's value replaces the gateway's; cookies add up.
	proxy := ReverseProxy(target)
	check(proxy, "access-control-allow-origin", "https://backend.example")
	check(proxy, "x-request-id", "backend-id")
	check(proxy, "set-cookie", "g=1; Path=/", "b=1; Path=/")

	// To keep the gateway's value, remove the backend's header in the hook.
	keep := ReverseProxy(target, WithModifyResponse(func(r *http.Response) error {
		r.Header.Del("Access-Control-Allow-Origin")
		r.Header.Del("X-Request-Id")
		return nil
	}))
	check(keep, "access-control-allow-origin", "https://gateway.example")
	check(keep, "x-request-id", "gateway-id")
	check(keep, "set-cookie", "g=1; Path=/", "b=1; Path=/")
}
