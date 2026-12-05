// Package storetest is a round-trip check for the typed getters of the
// session middleware, run against any [store.KV] a session can be stored in.
// It is for the tests of the session stores; it is not part of the API.
package storetest

import (
	"math"
	"strings"
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/middleware/session"
	"github.com/goceleris/celeris/middleware/store"
)

type namedInt int
type namedString string

// stored is a value handed to Session.Set and what the typed getters must
// return for it, both in the request that stored it and in a later request
// that loaded the session from the store.
type stored struct {
	key   string
	value any
	asInt int
	asF64 float64
}

func table() []stored {
	return []stored{
		{"int", 7, 7, 7},
		{"int8", int8(-8), -8, -8},
		{"int16", int16(1600), 1600, 1600},
		{"int32", int32(-320000), -320000, -320000},
		{"int64", int64(1) << 30, 1 << 30, 1 << 30},
		{"uint", uint(9), 9, 9},
		{"uint8", uint8(200), 200, 200},
		{"uint16", uint16(60000), 60000, 60000},
		{"uint32", uint32(4000000), 4000000, 4000000},
		{"uint64", uint64(1) << 30, 1 << 30, 1 << 30},
		{"namedInt", namedInt(11), 11, 11},
		{"float32whole", float32(3), 3, 3},
		{"float64whole", float64(4), 4, 4},
		{"float64frac", 1.5, 0, 1.5},
		{"float64neg", -2.0, -2, -2},
		{"float64over", 1e19, 0, 1e19},
		{"uint64over", uint64(math.MaxUint64), 0, 1.8446744073709552e19},
		{"zero", 0, 0, 0},
		{"string", "text", 0, 0},
		{"numstring", "5", 0, 0},
		{"bool", true, 0, 0},
		{"namedString", namedString("n"), 0, 0},
	}
}

func check(t *testing.T, where string, s *session.Session) {
	t.Helper()
	for _, c := range table() {
		if got := s.GetInt(c.key); got != c.asInt {
			t.Errorf("%s: GetInt(%q) = %d, want %d", where, c.key, got, c.asInt)
		}
		if got := s.GetFloat64(c.key); got != c.asF64 {
			t.Errorf("%s: GetFloat64(%q) = %v, want %v", where, c.key, got, c.asF64)
		}
	}
	if got := s.GetString("string"); got != "text" {
		t.Errorf("%s: GetString(string) = %q", where, got)
	}
	if got := s.GetString("namedString"); got != "n" {
		t.Errorf("%s: GetString(namedString) = %q, want n", where, got)
	}
	if got := s.GetString("int"); got != "" {
		t.Errorf("%s: GetString(int) = %q, want empty", where, got)
	}
	if !s.GetBool("bool") {
		t.Errorf("%s: GetBool(bool) = false", where)
	}
	if s.GetBool("string") || s.GetBool("missing") {
		t.Errorf("%s: GetBool true for a string or a missing key", where)
	}
	if got := s.GetInt("missing"); got != 0 {
		t.Errorf("%s: GetInt(missing) = %d", where, got)
	}
}

func cookieID(t *testing.T, ctx *celeris.Context) string {
	t.Helper()
	for _, h := range ctx.ResponseHeaders() {
		if h[0] == "set-cookie" {
			v, _, _ := strings.Cut(h[1], ";")
			_, id, ok := strings.Cut(v, "=")
			if ok && id != "" {
				return id
			}
		}
	}
	t.Fatal("no session cookie on the response")
	return ""
}

// RoundTrip stores numbers of every type in one request, loads them in the
// next request through the real store and the default JSON encoding, and
// checks the typed getters in both, and again through Handler.GetByID. It
// then counts visits with GetInt across several requests, as a visit counter
// does. kv must be empty and is used as the whole session store.
func RoundTrip(t *testing.T, kv store.KV) {
	t.Helper()
	h := session.NewHandler(session.Config{Store: kv})
	t.Cleanup(func() { _ = h.Close() })

	var id string
	first := func(c *celeris.Context) error {
		s := session.FromContext(c)
		for _, v := range table() {
			s.Set(v.key, v.value)
		}
		check(t, "same request", s)
		return nil
	}
	ctx, _ := celeristest.NewContextT(t, "GET", "/", celeristest.WithHandlers(h.Middleware(), first))
	if err := ctx.Next(); err != nil {
		t.Fatalf("first request: %v", err)
	}
	id = cookieID(t, ctx)

	ran := false
	second := func(c *celeris.Context) error {
		ran = true
		check(t, "next request", session.FromContext(c))
		return nil
	}
	ctx, _ = celeristest.NewContextT(t, "GET", "/", celeristest.WithCookie("celeris_session", id),
		celeristest.WithHandlers(h.Middleware(), second))
	if err := ctx.Next(); err != nil {
		t.Fatalf("second request: %v", err)
	}
	if !ran {
		t.Fatal("second request did not reach the handler")
	}

	got, err := h.GetByID(t.Context(), id)
	if err != nil || got == nil {
		t.Fatalf("GetByID: %v, %v", got, err)
	}
	check(t, "GetByID", got)

	// A visit counter written with GetInt counts up across requests.
	var counterID string
	for want := 1; want <= 4; want++ {
		var n int
		count := func(c *celeris.Context) error {
			s := session.FromContext(c)
			n = s.GetInt("visits") + 1
			s.Set("visits", n)
			return nil
		}
		opts := []celeristest.Option{celeristest.WithHandlers(h.Middleware(), count)}
		if counterID != "" {
			opts = append(opts, celeristest.WithCookie("celeris_session", counterID))
		}
		ctx, _ = celeristest.NewContextT(t, "GET", "/", opts...)
		if err := ctx.Next(); err != nil {
			t.Fatalf("visit %d: %v", want, err)
		}
		if counterID == "" {
			counterID = cookieID(t, ctx)
		}
		if n != want {
			t.Fatalf("visit counter after %d requests = %d", want, n)
		}
	}
}
