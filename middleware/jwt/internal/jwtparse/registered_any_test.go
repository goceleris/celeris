package jwtparse

import (
	"errors"
	"strings"
	"testing"
)

// Claims types a caller can supply through ClaimsFactory.

// embedValue embeds RegisteredClaims by value.
type embedValue struct {
	RegisteredClaims
	Role string `json:"role"`
}

// embedPointer embeds *RegisteredClaims.
type embedPointer struct {
	*RegisteredClaims
	Role string `json:"role"`
}

// base embeds RegisteredClaims; embedNested embeds base, two levels down.
type base struct {
	RegisteredClaims
}

type embedNested struct {
	base
	Role string `json:"role"`
}

// taggedOnly has iss, sub and aud JSON tags but neither embeds
// RegisteredClaims nor offers anything else the parser can read.
type taggedOnly struct {
	Issuer   string   `json:"iss"`
	Subject  string   `json:"sub"`
	Audience Audience `json:"aud"`
}

func (taggedOnly) Valid() error { return nil }

// getterOnly implements getter methods itself. The Claims interface has no
// getters, so the parser does not know them: it fails closed.
type getterOnly struct {
	Iss string   `json:"iss"`
	Sub string   `json:"sub"`
	Aud Audience `json:"aud"`
}

func (getterOnly) Valid() error            { return nil }
func (g getterOnly) GetIssuer() string     { return g.Iss }
func (g getterOnly) GetSubject() string    { return g.Sub }
func (g getterOnly) GetAudience() []string { return g.Aud }

type claimsCase struct {
	name string
	// fresh returns a new pointer-form instance for ParseWithClaims.
	fresh func() Claims
}

var registeredCarriers = []claimsCase{
	{"*RegisteredClaims", func() Claims { return &RegisteredClaims{} }},
	{"*embedValue", func() Claims { return &embedValue{} }},
	{"*embedPointer", func() Claims { return &embedPointer{} }},
	{"*embedNested", func() Claims { return &embedNested{} }},
	{"MapClaims", func() Claims { return MapClaims{} }},
}

func parseWith(t *testing.T, opt ParserOption, c Claims, payload MapClaims) error {
	t.Helper()
	key := hmacKey()
	tok := mustSignToken(t, SigningMethodHS256, payload, key)
	_, err := NewParser(opt).ParseWithClaims(tok, c, func(_ *Token) (any, error) { return key, nil })
	return err
}

func TestRegisteredChecksAnyClaimsType(t *testing.T) {
	for _, cc := range registeredCarriers {
		t.Run(cc.name, func(t *testing.T) {
			// Issuer.
			if err := parseWith(t, WithIssuer("https://auth.example"), cc.fresh(), MapClaims{"iss": "https://auth.example"}); err != nil {
				t.Errorf("issuer, right value: %v", err)
			}
			if err := parseWith(t, WithIssuer("https://auth.example"), cc.fresh(), MapClaims{"iss": "https://other.example"}); !errors.Is(err, ErrInvalidIssuer) {
				t.Errorf("issuer, wrong value: got %v, want ErrInvalidIssuer", err)
			}
			if err := parseWith(t, WithIssuer("https://auth.example"), cc.fresh(), MapClaims{"sub": "ada"}); !errors.Is(err, ErrInvalidIssuer) {
				t.Errorf("issuer, absent: got %v, want ErrInvalidIssuer", err)
			}
			// Subject.
			if err := parseWith(t, WithSubject("ada"), cc.fresh(), MapClaims{"sub": "ada"}); err != nil {
				t.Errorf("subject, right value: %v", err)
			}
			if err := parseWith(t, WithSubject("ada"), cc.fresh(), MapClaims{"sub": "grace"}); !errors.Is(err, ErrInvalidSubject) {
				t.Errorf("subject, wrong value: got %v, want ErrInvalidSubject", err)
			}
			if err := parseWith(t, WithSubject("ada"), cc.fresh(), MapClaims{"iss": "x"}); !errors.Is(err, ErrInvalidSubject) {
				t.Errorf("subject, absent: got %v, want ErrInvalidSubject", err)
			}
			// Audience as a single string.
			if err := parseWith(t, WithAudience("api"), cc.fresh(), MapClaims{"aud": "api"}); err != nil {
				t.Errorf("audience string, right value: %v", err)
			}
			if err := parseWith(t, WithAudience("api"), cc.fresh(), MapClaims{"aud": "web"}); !errors.Is(err, ErrInvalidAudience) {
				t.Errorf("audience string, wrong value: got %v, want ErrInvalidAudience", err)
			}
			// Audience as an array.
			if err := parseWith(t, WithAudience("api"), cc.fresh(), MapClaims{"aud": []string{"web", "api"}}); err != nil {
				t.Errorf("audience array, right value: %v", err)
			}
			if err := parseWith(t, WithAudience("api"), cc.fresh(), MapClaims{"aud": []string{"web", "cli"}}); !errors.Is(err, ErrInvalidAudience) {
				t.Errorf("audience array, wrong value: got %v, want ErrInvalidAudience", err)
			}
			if err := parseWith(t, WithAudience("api"), cc.fresh(), MapClaims{"sub": "ada"}); !errors.Is(err, ErrInvalidAudience) {
				t.Errorf("audience, absent: got %v, want ErrInvalidAudience", err)
			}
		})
	}
}

// A struct that has the claims as JSON fields but nothing the parser can read
// fails closed, and the error names the way to fix it.
func TestRegisteredChecksUnreadableClaimsFailClosed(t *testing.T) {
	cases := []struct {
		name  string
		fresh func() Claims
	}{
		{"taggedOnly", func() Claims { return &taggedOnly{} }},
		{"getterOnly", func() Claims { return &getterOnly{} }},
	}
	payload := MapClaims{"iss": "https://auth.example", "sub": "ada", "aud": "api"}
	checks := []struct {
		name string
		opt  ParserOption
		want error
	}{
		{"issuer", WithIssuer("https://auth.example"), ErrInvalidIssuer},
		{"subject", WithSubject("ada"), ErrInvalidSubject},
		{"audience", WithAudience("api"), ErrInvalidAudience},
	}
	for _, cc := range cases {
		for _, ck := range checks {
			t.Run(cc.name+"/"+ck.name, func(t *testing.T) {
				err := parseWith(t, ck.opt, cc.fresh(), payload)
				if !errors.Is(err, ck.want) {
					t.Fatalf("got %v, want %v", err, ck.want)
				}
				msg := err.Error()
				if !strings.Contains(msg, "RegisteredClaims") || !strings.Contains(msg, cc.name) {
					t.Errorf("error %q should name the claims type %s and say to embed RegisteredClaims", msg, cc.name)
				}
			})
		}
	}
}

// The value forms of the claims types cannot go through Parse (encoding/json
// refuses to decode into a non-pointer), so the checks are called directly.
func TestRegisteredChecksValueForms(t *testing.T) {
	rc := RegisteredClaims{Issuer: "iss-a", Subject: "sub-a", Audience: Audience{"aud-a", "aud-b"}}
	forms := map[string]Claims{
		"RegisteredClaims": rc,
		"embedValue":       embedValue{RegisteredClaims: rc},
		"embedPointer":     embedPointer{RegisteredClaims: &rc},
		"*embedPointer":    &embedPointer{RegisteredClaims: &rc},
		"embedNested":      embedNested{base: base{RegisteredClaims: rc}},
	}
	for name, c := range forms {
		t.Run(name, func(t *testing.T) {
			if err := NewParser(WithIssuer("iss-a")).checkIssuer(c); err != nil {
				t.Errorf("issuer, right: %v", err)
			}
			if err := NewParser(WithIssuer("iss-x")).checkIssuer(c); !errors.Is(err, ErrInvalidIssuer) {
				t.Errorf("issuer, wrong: %v", err)
			}
			if err := NewParser(WithSubject("sub-a")).checkSubject(c); err != nil {
				t.Errorf("subject, right: %v", err)
			}
			if err := NewParser(WithSubject("sub-x")).checkSubject(c); !errors.Is(err, ErrInvalidSubject) {
				t.Errorf("subject, wrong: %v", err)
			}
			if err := NewParser(WithAudience("aud-b")).checkAudience(c); err != nil {
				t.Errorf("audience, right: %v", err)
			}
			if err := NewParser(WithAudience("aud-x")).checkAudience(c); !errors.Is(err, ErrInvalidAudience) {
				t.Errorf("audience, wrong: %v", err)
			}
		})
	}
}

// Parse itself refuses the value form of a claims struct, before any check,
// because the claims cannot be decoded into it.
func TestParseRefusesValueFormClaims(t *testing.T) {
	err := parseWith(t, WithIssuer("https://auth.example"), embedValue{}, MapClaims{"iss": "https://auth.example"})
	if err == nil {
		t.Fatal("value-form claims were accepted")
	}
	if errors.Is(err, ErrInvalidIssuer) {
		t.Fatalf("expected a decode error before the issuer check, got %v", err)
	}
}

// The exact case of the original report: the user's struct embeds
// RegisteredClaims, the token comes from the right issuer.
func TestIssuerWithOwnStructEmbeddingRegisteredClaims(t *testing.T) {
	type userClaims struct {
		RegisteredClaims
		Role string `json:"role"`
	}
	c := &userClaims{}
	if err := parseWith(t, WithIssuer("https://auth.example"), c, MapClaims{"sub": "ada", "iss": "https://auth.example", "role": "admin"}); err != nil {
		t.Fatalf("right issuer refused: %v", err)
	}
	if c.Role != "admin" || c.Subject != "ada" {
		t.Fatalf("claims not decoded: %+v", c)
	}
}

// nilEmbed embeds *RegisteredClaims and has its own Valid, so a token that
// carries no registered claims leaves the embedded pointer nil and reaches the
// checks. An absent claim is a wrong claim: the plain sentinel, no panic.
type nilEmbed struct {
	*RegisteredClaims
	Role string `json:"role"`
}

func (c *nilEmbed) Valid() error { return nil }

func TestRegisteredChecksNilEmbeddedPointer(t *testing.T) {
	checks := []struct {
		name string
		opt  ParserOption
		want error
	}{
		{"issuer", WithIssuer("https://auth.example"), ErrInvalidIssuer},
		{"subject", WithSubject("ada"), ErrInvalidSubject},
		{"audience", WithAudience("api"), ErrInvalidAudience},
	}
	for _, ck := range checks {
		t.Run(ck.name, func(t *testing.T) {
			c := &nilEmbed{}
			err := parseWith(t, ck.opt, c, MapClaims{"role": "admin"})
			if c.RegisteredClaims != nil {
				t.Fatal("test setup: the embedded pointer was allocated")
			}
			if !errors.Is(err, ck.want) {
				t.Fatalf("got %v, want %v", err, ck.want)
			}
			if strings.Contains(err.Error(), "does not embed") {
				t.Errorf("an absent claim was reported as an unreadable type: %v", err)
			}
		})
	}
}
