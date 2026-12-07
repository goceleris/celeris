package jwt_test

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/middleware/jwt"
)

// The parse options WithIssuer, WithAudience and WithSubject have to work with
// a ClaimsFactory that returns the caller's own claims struct, through the
// public API only.

type userClaims struct {
	jwt.RegisteredClaims
	Role string `json:"role"`
}

type userClaimsPtr struct {
	*jwt.RegisteredClaims
	Role string `json:"role"`
}

// plainClaims carries the claims as JSON fields but does not embed
// jwt.RegisteredClaims.
type plainClaims struct {
	Issuer string `json:"iss"`
}

func (plainClaims) Valid() error { return nil }

var claimsSecret = []byte("a secret of more than thirty-two bytes")

func serveWithClaims(t *testing.T, cfg jwt.Config, payload jwt.MapClaims) (*celeristest.ResponseRecorder, error) {
	t.Helper()
	cfg.SigningKey = claimsSecret
	tok, err := jwt.SignToken(jwt.SigningMethodHS256, payload, claimsSecret)
	if err != nil {
		t.Fatal(err)
	}
	handler := func(c *celeris.Context) error { return c.NoContent(204) }
	ctx, rec := celeristest.NewContextT(t, "GET", "/",
		celeristest.WithHandlers(jwt.New(cfg), handler),
		celeristest.WithHeader("authorization", "Bearer "+tok),
	)
	err = ctx.Next()
	return rec, err
}

func TestParseOptionsWithOwnClaimsStruct(t *testing.T) {
	factories := map[string]func() jwt.Claims{
		"embedded value":   func() jwt.Claims { return &userClaims{} },
		"embedded pointer": func() jwt.Claims { return &userClaimsPtr{} },
		"RegisteredClaims": func() jwt.Claims { return &jwt.RegisteredClaims{} },
		"MapClaims":        func() jwt.Claims { return jwt.MapClaims{} },
	}
	payload := jwt.MapClaims{"sub": "ada", "iss": "https://auth.example", "aud": []string{"web", "api"}, "role": "admin"}
	options := []struct {
		name        string
		right, wrng jwt.ParserOption
	}{
		{"issuer", jwt.WithIssuer("https://auth.example"), jwt.WithIssuer("https://other.example")},
		{"subject", jwt.WithSubject("ada"), jwt.WithSubject("grace")},
		{"audience", jwt.WithAudience("api"), jwt.WithAudience("cli")},
	}
	for fname, factory := range factories {
		for _, o := range options {
			t.Run(fname+"/"+o.name+"/right", func(t *testing.T) {
				rec, err := serveWithClaims(t, jwt.Config{ClaimsFactory: factory, ParseOptions: []jwt.ParserOption{o.right}}, payload)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if rec.StatusCode != 204 {
					t.Fatalf("status %d, want 204", rec.StatusCode)
				}
			})
			t.Run(fname+"/"+o.name+"/wrong", func(t *testing.T) {
				_, err := serveWithClaims(t, jwt.Config{ClaimsFactory: factory, ParseOptions: []jwt.ParserOption{o.wrng}}, payload)
				var he *celeris.HTTPError
				if !errors.As(err, &he) || he.Code != 401 {
					t.Fatalf("got %v, want a 401 HTTPError", err)
				}
			})
		}
	}
}

// The three options together on the caller's struct, and the claims reach the
// handler as the caller's type.
func TestParseOptionsWithOwnClaimsStructAllThree(t *testing.T) {
	var got *userClaims
	cfg := jwt.Config{
		SigningKey:    claimsSecret,
		ClaimsFactory: func() jwt.Claims { return &userClaims{} },
		ParseOptions: []jwt.ParserOption{
			jwt.WithIssuer("https://auth.example"), jwt.WithAudience("api"), jwt.WithSubject("ada"),
		},
	}
	tok, err := jwt.SignToken(jwt.SigningMethodHS256,
		jwt.MapClaims{"sub": "ada", "iss": "https://auth.example", "aud": "api", "role": "admin"}, claimsSecret)
	if err != nil {
		t.Fatal(err)
	}
	handler := func(c *celeris.Context) error {
		got, _ = jwt.ClaimsFromContext[*userClaims](c)
		return c.NoContent(204)
	}
	ctx, rec := celeristest.NewContextT(t, "GET", "/",
		celeristest.WithHandlers(jwt.New(cfg), handler),
		celeristest.WithHeader("authorization", "Bearer "+tok),
	)
	if err := ctx.Next(); err != nil {
		t.Fatal(err)
	}
	if rec.StatusCode != 204 || got == nil || got.Role != "admin" || got.Subject != "ada" {
		t.Fatalf("status %d, claims %+v", rec.StatusCode, got)
	}
}

// A claims struct the parser cannot read the registered claims from is
// refused per request, and the cause names the fix. (A constant type fails
// at construction instead: TestNewPanicsForUnreadableClaimsType.)
func TestParseOptionsWithUnreadableClaimsStruct(t *testing.T) {
	// New checks the type with its first call to the factory; a factory that
	// returns another type afterwards still gets the per-request refusal.
	calls := 0
	_, err := serveWithClaims(t, jwt.Config{
		ClaimsFactory: func() jwt.Claims {
			calls++
			if calls == 1 {
				return &userClaims{}
			}
			return &plainClaims{}
		},
		ParseOptions: []jwt.ParserOption{jwt.WithIssuer("https://auth.example")},
	}, jwt.MapClaims{"iss": "https://auth.example"})
	var he *celeris.HTTPError
	if !errors.As(err, &he) || he.Code != 401 {
		t.Fatalf("got %v, want a 401 HTTPError", err)
	}
	if !errors.Is(err, jwt.ErrInvalidIssuer) {
		t.Errorf("error %v should match ErrInvalidIssuer", err)
	}
	if msg := err.Error(); !strings.Contains(msg, "plainClaims") || !strings.Contains(msg, "RegisteredClaims") {
		t.Errorf("error %q should name the claims type and say to embed RegisteredClaims", msg)
	}
}

func mustPanic(t *testing.T, want string, f func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("did not panic")
		}
		if msg, _ := r.(string); !strings.Contains(msg, want) {
			t.Fatalf("panic %v does not contain %q", r, want)
		}
	}()
	f()
}

// A claims type the issuer, audience and subject options cannot read fails at
// construction with the same message, not as a 401 on every request.
func TestNewPanicsForUnreadableClaimsType(t *testing.T) {
	for name, opt := range map[string]jwt.ParserOption{
		"issuer":   jwt.WithIssuer("https://auth.example"),
		"audience": jwt.WithAudience("api"),
		"subject":  jwt.WithSubject("ada"),
	} {
		t.Run(name+"/factory", func(t *testing.T) {
			mustPanic(t, "does not embed RegisteredClaims", func() {
				jwt.New(jwt.Config{SigningKey: claimsSecret, ClaimsFactory: func() jwt.Claims { return &plainClaims{} }, ParseOptions: []jwt.ParserOption{opt}})
			})
		})
		t.Run(name+"/template", func(t *testing.T) {
			mustPanic(t, "embed jwt.RegisteredClaims", func() {
				jwt.New(jwt.Config{SigningKey: claimsSecret, Claims: &plainClaims{}, ParseOptions: []jwt.ParserOption{opt}})
			})
		})
	}
	// Without the options, or with a readable type, nothing changes.
	calls := 0
	jwt.New(jwt.Config{SigningKey: claimsSecret, ClaimsFactory: func() jwt.Claims { calls++; return &plainClaims{} }})
	if calls != 0 {
		t.Errorf("the factory was called %d times at construction without the options", calls)
	}
	jwt.New(jwt.Config{SigningKey: claimsSecret, ClaimsFactory: func() jwt.Claims { return &userClaims{} }, ParseOptions: []jwt.ParserOption{jwt.WithIssuer("x")}})
	jwt.New(jwt.Config{SigningKey: claimsSecret, Claims: &userClaims{}, ParseOptions: []jwt.ParserOption{jwt.WithIssuer("x")}})
	jwt.New(jwt.Config{SigningKey: claimsSecret, ParseOptions: []jwt.ParserOption{jwt.WithIssuer("x")}})
}

// A struct embedding *RegisteredClaims, without a Valid of its own, with a
// token that has no registered claim: 401 with the reason, no panic.
func TestNilEmbeddedRegisteredClaimsIs401(t *testing.T) {
	for name, opts := range map[string][]jwt.ParserOption{"no options": nil, "issuer": {jwt.WithIssuer("x")}} {
		t.Run(name, func(t *testing.T) {
			_, err := serveWithClaims(t, jwt.Config{ClaimsFactory: func() jwt.Claims { return &userClaimsPtr{} }, ParseOptions: opts}, jwt.MapClaims{"role": "admin"})
			var he *celeris.HTTPError
			if !errors.As(err, &he) || he.Code != 401 {
				t.Fatalf("got %v, want a 401 HTTPError", err)
			}
			if !strings.Contains(err.Error(), "no registered claims") {
				t.Errorf("error does not say what is wrong: %v", err)
			}
		})
	}
}

// WithLeeway through the middleware with the caller's struct.
func TestLeewayWithOwnClaimsStruct(t *testing.T) {
	soon := time.Now().Add(-30 * time.Second).Unix()
	long := time.Now().Add(-5 * time.Minute).Unix()
	cfg := jwt.Config{
		ClaimsFactory: func() jwt.Claims { return &userClaims{} },
		ParseOptions:  []jwt.ParserOption{jwt.WithLeeway(time.Minute)},
	}
	rec, err := serveWithClaims(t, cfg, jwt.MapClaims{"exp": soon})
	if err != nil || rec.StatusCode != 204 {
		t.Fatalf("inside the leeway: %v, status %d", err, rec.StatusCode)
	}
	_, err = serveWithClaims(t, cfg, jwt.MapClaims{"exp": long})
	var he *celeris.HTTPError
	if !errors.As(err, &he) || he.Code != 401 {
		t.Fatalf("outside the leeway: got %v, want 401", err)
	}
}

type userClaimsPtrOwnValid struct {
	*jwt.RegisteredClaims
	Role string `json:"role"`
}

func (c *userClaimsPtrOwnValid) Valid() error { return nil }

// The same token with a struct that has a Valid of its own: accepted without
// options (its Valid decides, as before), refused by an option that reads the
// absent claim.
func TestNilEmbeddedRegisteredClaimsOwnValid(t *testing.T) {
	factory := func() jwt.Claims { return &userClaimsPtrOwnValid{} }
	rec, err := serveWithClaims(t, jwt.Config{ClaimsFactory: factory}, jwt.MapClaims{"role": "admin"})
	if err != nil || rec.StatusCode != 204 {
		t.Fatalf("no options: %v, status %d, want 204", err, rec.StatusCode)
	}
	_, err = serveWithClaims(t, jwt.Config{ClaimsFactory: factory, ParseOptions: []jwt.ParserOption{jwt.WithIssuer("x")}}, jwt.MapClaims{"role": "admin"})
	var he *celeris.HTTPError
	if !errors.As(err, &he) || he.Code != 401 || !errors.Is(err, jwt.ErrInvalidIssuer) {
		t.Fatalf("issuer option: got %v, want 401 ErrInvalidIssuer", err)
	}
	if !strings.Contains(err.Error(), "the token has no registered claims") {
		t.Errorf("error does not say the claim is absent: %v", err)
	}
}

type userClaimsDerefValid struct {
	*jwt.RegisteredClaims
	Role string `json:"role"`
}

func (c *userClaimsDerefValid) Valid() error {
	_ = c.Subject // dereferences the nil embedded pointer
	return nil
}

// A Valid of the caller's own that dereferences the nil embedded pointer: 401
// with the reason, no panic reaching the chain.
func TestNilEmbeddedOwnValidThatPanicsIs401(t *testing.T) {
	_, err := serveWithClaims(t, jwt.Config{ClaimsFactory: func() jwt.Claims { return &userClaimsDerefValid{} }}, jwt.MapClaims{"role": "admin"})
	var he *celeris.HTTPError
	if !errors.As(err, &he) || he.Code != 401 {
		t.Fatalf("got %v, want a 401 HTTPError", err)
	}
	if !strings.Contains(err.Error(), "the token has no registered claims (claims type ") || !strings.Contains(err.Error(), "has a nil pointer on the way to its RegisteredClaims) and Valid panicked") {
		t.Errorf("error does not say what is wrong: %v", err)
	}
}

// Base sits between the caller's struct and RegisteredClaims behind a pointer.
type Base struct {
	jwt.RegisteredClaims
}

type userClaimsViaBase struct {
	*Base
	Role string `json:"role"`
}

type userClaimsViaBaseOwnValid struct {
	*Base
	Role string `json:"role"`
}

func (c *userClaimsViaBaseOwnValid) Valid() error { return nil }

// A nil pointer above RegisteredClaims through the middleware: construction
// works with the options (the zero value from the factory has the nil
// pointer), and the requests answer as for a nil embedded *RegisteredClaims.
func TestNilPointerAboveRegisteredClaimsThroughMiddleware(t *testing.T) {
	noClaims := jwt.MapClaims{"role": "admin"}
	var he *celeris.HTTPError

	_, err := serveWithClaims(t, jwt.Config{ClaimsFactory: func() jwt.Claims { return &userClaimsViaBase{} }, ParseOptions: []jwt.ParserOption{jwt.WithIssuer("x")}}, noClaims)
	if !errors.As(err, &he) || he.Code != 401 || !strings.Contains(err.Error(), "Valid panicked") {
		t.Fatalf("no own Valid: got %v, want 401 with the reason", err)
	}
	rec, err := serveWithClaims(t, jwt.Config{ClaimsFactory: func() jwt.Claims { return &userClaimsViaBaseOwnValid{} }}, noClaims)
	if err != nil || rec.StatusCode != 204 {
		t.Fatalf("own Valid, no options: %v, status %d, want 204", err, rec.StatusCode)
	}
	_, err = serveWithClaims(t, jwt.Config{ClaimsFactory: func() jwt.Claims { return &userClaimsViaBaseOwnValid{} }, ParseOptions: []jwt.ParserOption{jwt.WithSubject("ada")}}, noClaims)
	if !errors.As(err, &he) || he.Code != 401 || !errors.Is(err, jwt.ErrInvalidSubject) {
		t.Fatalf("own Valid, subject option: got %v, want 401 ErrInvalidSubject", err)
	}
	rec, err = serveWithClaims(t, jwt.Config{ClaimsFactory: func() jwt.Claims { return &userClaimsViaBase{} }, ParseOptions: []jwt.ParserOption{jwt.WithIssuer("https://auth.example")}}, jwt.MapClaims{"iss": "https://auth.example"})
	if err != nil || rec.StatusCode != 204 {
		t.Fatalf("registered claims present: %v, status %d, want 204", err, rec.StatusCode)
	}
}

// A typed nil Config.Claims template (or a factory returning one) with an
// option: New checks the type and builds, as on main.
func TestNewWithTypedNilTemplate(t *testing.T) {
	jwt.New(jwt.Config{SigningKey: claimsSecret, Claims: (*userClaims)(nil), ParseOptions: []jwt.ParserOption{jwt.WithIssuer("x")}})
	jwt.New(jwt.Config{SigningKey: claimsSecret, Claims: (*userClaimsPtr)(nil), ParseOptions: []jwt.ParserOption{jwt.WithIssuer("x")}})
	jwt.New(jwt.Config{SigningKey: claimsSecret, ClaimsFactory: func() jwt.Claims { return (*userClaimsViaBase)(nil) }, ParseOptions: []jwt.ParserOption{jwt.WithAudience("x")}})
	mustPanic(t, "does not embed RegisteredClaims", func() {
		jwt.New(jwt.Config{SigningKey: claimsSecret, Claims: (*plainClaims)(nil), ParseOptions: []jwt.ParserOption{jwt.WithIssuer("x")}})
	})
	// The typed nil template still serves: cloneClaims makes a fresh value.
	rec, err := serveWithClaims(t, jwt.Config{Claims: (*userClaims)(nil), ParseOptions: []jwt.ParserOption{jwt.WithIssuer("https://auth.example")}}, jwt.MapClaims{"iss": "https://auth.example"})
	if err != nil || rec.StatusCode != 204 {
		t.Fatalf("typed nil template: %v, status %d", err, rec.StatusCode)
	}
}
