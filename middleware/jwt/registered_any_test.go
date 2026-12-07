package jwt_test

import (
	"errors"
	"strings"
	"testing"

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
// refused, and the cause names the fix.
func TestParseOptionsWithUnreadableClaimsStruct(t *testing.T) {
	_, err := serveWithClaims(t, jwt.Config{
		ClaimsFactory: func() jwt.Claims { return &plainClaims{} },
		ParseOptions:  []jwt.ParserOption{jwt.WithIssuer("https://auth.example")},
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
