package jwtparse

import (
	"errors"
	"strings"
	"testing"
	"time"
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
			if err := NewParser(WithIssuer("iss-a")).issuerError(c); err != nil {
				t.Errorf("issuer, right: %v", err)
			}
			if err := NewParser(WithIssuer("iss-x")).issuerError(c); !errors.Is(err, ErrInvalidIssuer) {
				t.Errorf("issuer, wrong: %v", err)
			}
			if err := NewParser(WithSubject("sub-a")).subjectError(c); err != nil {
				t.Errorf("subject, right: %v", err)
			}
			if err := NewParser(WithSubject("sub-x")).subjectError(c); !errors.Is(err, ErrInvalidSubject) {
				t.Errorf("subject, wrong: %v", err)
			}
			if err := NewParser(WithAudience("aud-b")).audienceError(c); err != nil {
				t.Errorf("audience, right: %v", err)
			}
			if err := NewParser(WithAudience("aud-x")).audienceError(c); !errors.Is(err, ErrInvalidAudience) {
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

// nilEmbed embeds *RegisteredClaims and has its own Valid; nilEmbedPromoted
// embeds it without one, so Valid is promoted from the nil pointer. A token
// without any registered claim leaves the pointer nil.
type nilEmbed struct {
	*RegisteredClaims
	Role string `json:"role"`
}

func (c *nilEmbed) Valid() error { return nil }

type nilEmbedPromoted struct {
	*RegisteredClaims
	Role string `json:"role"`
}

// nestedOwnValid declares Valid on the struct it embeds on the way to the
// nil pointer: that is a Valid of the caller's own too.
type nestedOwnBase struct {
	*RegisteredClaims
}

func (b *nestedOwnBase) Valid() error { return nil }

type nestedOwnValid struct {
	nestedOwnBase
	Role string `json:"role"`
}

// valueOwnValid declares Valid with a value receiver.
type valueOwnValid struct {
	*RegisteredClaims
	Role string `json:"role"`
}

func (valueOwnValid) Valid() error { return nil }

// A token with none of the registered claims leaves the embedded
// *RegisteredClaims nil. The three cases:
//   - no Valid of the struct's own: the promoted Valid panics on the nil
//     pointer; the panic is recovered and the token refused, whatever the
//     options, with the reason;
//   - a Valid of its own and no option that reads a registered claim:
//     accepted, the struct's Valid decides (as before);
//   - a Valid of its own and an issuer, audience or subject option: refused by
//     that check, as an absent claim, with the reason.
func TestParseNilEmbeddedRegisteredClaims(t *testing.T) {
	payload := MapClaims{"role": "admin"}
	readers := map[string]struct {
		opt  ParserOption
		want error
	}{
		"issuer":   {WithIssuer("https://auth.example"), ErrInvalidIssuer},
		"subject":  {WithSubject("ada"), ErrInvalidSubject},
		"audience": {WithAudience("api"), ErrInvalidAudience},
	}
	others := map[string]ParserOption{
		"leeway": WithLeeway(time.Minute),
		"none":   WithValidMethods([]string{"HS256"}),
	}

	t.Run("no own Valid", func(t *testing.T) {
		all := map[string]ParserOption{}
		for n, r := range readers {
			all[n] = r.opt
		}
		for n, o := range others {
			all[n] = o
		}
		for n, opt := range all {
			t.Run(n, func(t *testing.T) {
				err := parseWith(t, opt, &nilEmbedPromoted{}, payload)
				if err == nil {
					t.Fatal("token accepted")
				}
				if !isNilEmbeddedRefusal(err) {
					t.Errorf("error does not say what is wrong: %v", err)
				}
			})
		}
	})

	owns := map[string]func() Claims{
		"pointer receiver": func() Claims { return &nilEmbed{} },
		"value receiver":   func() Claims { return &valueOwnValid{} },
		"nested":           func() Claims { return &nestedOwnValid{} },
	}
	for on, fresh := range owns {
		t.Run("own Valid, "+on, func(t *testing.T) {
			for n, opt := range others {
				t.Run(n, func(t *testing.T) {
					if err := parseWith(t, opt, fresh(), payload); err != nil {
						t.Fatalf("refused, the struct's own Valid accepts it: %v", err)
					}
				})
			}
			for n, r := range readers {
				t.Run(n, func(t *testing.T) {
					err := parseWith(t, r.opt, fresh(), payload)
					if !errors.Is(err, r.want) {
						t.Fatalf("got %v, want %v", err, r.want)
					}
					if !strings.Contains(err.Error(), "the token has no registered claims (claims type ") || !strings.Contains(err.Error(), "has a nil pointer on the way to its RegisteredClaims)") || strings.Contains(err.Error(), "Valid panicked") {
						t.Errorf("error does not say it is the absent claim: %v", err)
					}
				})
			}
		})
	}

	// With one registered claim present the pointer is allocated and the
	// token goes through.
	if err := parseWith(t, WithSubject("ada"), &nilEmbedPromoted{}, MapClaims{"sub": "ada"}); err != nil {
		t.Fatalf("token with a registered claim refused: %v", err)
	}
}

// derefOwnValid has a Valid of its own that reads the embedded pointer
// without a nil check: with a token that has no registered claims it panics
// itself. The token is refused with the message, not a panic.
type derefOwnValid struct {
	*RegisteredClaims
	Role string `json:"role"`
}

func (c *derefOwnValid) Valid() error {
	if c.Issuer == "" { // dereferences the nil embedded pointer
		return nil
	}
	return nil
}

func TestParseNilEmbeddedOwnValidThatPanics(t *testing.T) {
	err := parseWith(t, WithValidMethods([]string{"HS256"}), &derefOwnValid{}, MapClaims{"role": "admin"})
	if err == nil {
		t.Fatal("token accepted")
	}
	if !isNilEmbeddedRefusal(err) {
		t.Errorf("error %q is not the refusal of a token without registered claims", err)
	}
}

// isNilEmbeddedRefusal reports whether err is the refusal of a token that
// carries no registered claims by a claims type that reaches RegisteredClaims
// through a nil pointer and whose Valid cannot run on it: it names the token's
// lack and the remedy, matches no sentinel, and does not speak of a panic.
func isNilEmbeddedRefusal(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, s := range []error{ErrTokenMalformed, ErrTokenUnverifiable, ErrTokenSignatureInvalid, ErrTokenExpired, ErrTokenNotValidYet, ErrTokenUsedBeforeIssued, ErrAlgNone, ErrInvalidIssuer, ErrInvalidAudience, ErrInvalidSubject} {
		if errors.Is(err, s) {
			return false
		}
	}
	return strings.HasPrefix(msg, "the token carries no registered claims: claims type ") &&
		strings.Contains(msg, " embeds RegisteredClaims through a pointer, which stays nil for such a token") &&
		strings.Contains(msg, "embed RegisteredClaims by value or give ") &&
		strings.Contains(msg, " a Valid of its own that does not read through the nil pointer") &&
		!strings.Contains(msg, "panic")
}

// Outside the nil case nothing is recovered: a panic in a struct's own Valid
// reaches the caller as before.
type panickyValid struct {
	RegisteredClaims
}

func (c *panickyValid) Valid() error { panic("own Valid") }

func TestParseDoesNotRecoverOtherPanics(t *testing.T) {
	defer func() {
		if r := recover(); r != "own Valid" {
			t.Fatalf("recovered %v, want the struct's own panic to reach the caller", r)
		}
	}()
	_ = parseWith(t, WithValidMethods([]string{"HS256"}), &panickyValid{}, MapClaims{"role": "admin"})
	t.Fatal("no panic")
}

// Called directly, an absent claim behind a nil embedded pointer is a wrong
// claim (the plain sentinel), not an unreadable type.
func TestRegisteredChecksNilEmbeddedPointerDirect(t *testing.T) {
	c := &nilEmbed{}
	if err := NewParser(WithIssuer("x")).issuerError(c); !errors.Is(err, ErrInvalidIssuer) || strings.Contains(err.Error(), "does not embed") {
		t.Errorf("issuer: %v", err)
	}
	if err := NewParser(WithSubject("x")).subjectError(c); !errors.Is(err, ErrInvalidSubject) || strings.Contains(err.Error(), "does not embed") {
		t.Errorf("subject: %v", err)
	}
	if err := NewParser(WithAudience("x")).audienceError(c); !errors.Is(err, ErrInvalidAudience) || strings.Contains(err.Error(), "does not embed") {
		t.Errorf("audience: %v", err)
	}
}

// WithLeeway on a claims struct: inside the leeway accepted, outside refused,
// for exp, nbf and iat, with the struct embedding RegisteredClaims by value,
// by pointer and nested, and with a Valid of its own that has to keep running.
type leewayOwnValid struct {
	RegisteredClaims
	Role string `json:"role"`
}

func (c *leewayOwnValid) Valid() error {
	if c.Role == "banned" {
		return errors.New("banned")
	}
	return c.RegisteredClaims.Valid()
}

func TestWithLeewayOnClaimsStruct(t *testing.T) {
	carriers := []claimsCase{
		{"*embedValue", func() Claims { return &embedValue{} }},
		{"*embedPointer", func() Claims { return &embedPointer{} }},
		{"*embedNested", func() Claims { return &embedNested{} }},
		{"*RegisteredClaims", func() Claims { return &RegisteredClaims{} }},
		{"MapClaims", func() Claims { return MapClaims{} }},
		{"*leewayOwnValid", func() Claims { return &leewayOwnValid{} }},
	}
	now := time.Now()
	leeway := time.Minute
	cases := []struct {
		name    string
		payload MapClaims
		want    error
	}{
		{"exp inside", MapClaims{"exp": now.Add(-30 * time.Second).Unix()}, nil},
		{"exp outside", MapClaims{"exp": now.Add(-2 * time.Minute).Unix()}, ErrTokenExpired},
		{"nbf inside", MapClaims{"nbf": now.Add(30 * time.Second).Unix()}, nil},
		{"nbf outside", MapClaims{"nbf": now.Add(2 * time.Minute).Unix()}, ErrTokenNotValidYet},
		{"iat inside", MapClaims{"iat": now.Add(30 * time.Second).Unix()}, nil},
		{"iat outside", MapClaims{"iat": now.Add(2 * time.Minute).Unix()}, ErrTokenUsedBeforeIssued},
	}
	for _, cc := range carriers {
		for _, tc := range cases {
			t.Run(cc.name+"/"+tc.name, func(t *testing.T) {
				c := cc.fresh()
				err := parseWith(t, WithLeeway(leeway), c, tc.payload)
				if tc.want == nil && err != nil {
					t.Fatalf("inside the leeway, refused: %v", err)
				}
				if tc.want != nil && !errors.Is(err, tc.want) {
					t.Fatalf("outside the leeway: got %v, want %v", err, tc.want)
				}
				// The claims keep the token's own times, not the shifted ones.
				if rc, ok := RegisteredOf(c); ok && rc != nil {
					for _, k := range []string{"exp", "nbf", "iat"} {
						want, has := tc.payload[k].(int64)
						var got *NumericDate
						switch k {
						case "exp":
							got = rc.ExpiresAt
						case "nbf":
							got = rc.NotBefore
						case "iat":
							got = rc.IssuedAt
						}
						if has && got != nil && got.Unix() != want {
							t.Errorf("%s was left shifted: %d, want %d", k, got.Unix(), want)
						}
					}
				}
			})
		}
	}
}

// A Valid of the struct's own that fails for another reason still refuses the
// token inside the leeway: the leeway relaxes the time claims only.
func TestWithLeewayKeepsOwnValidChecks(t *testing.T) {
	payload := MapClaims{"exp": time.Now().Add(-30 * time.Second).Unix(), "role": "banned"}
	err := parseWith(t, WithLeeway(time.Minute), &leewayOwnValid{}, payload)
	if err == nil {
		t.Fatal("a token the struct's own Valid refuses was accepted inside the leeway")
	}
}

// CheckClaimsType is what the middleware calls at construction.
func TestCheckClaimsType(t *testing.T) {
	none := NewParser()
	if ChecksRegisteredClaims(none) || CheckClaimsType(none, &taggedOnly{}) != nil {
		t.Error("a parser without the options must accept any claims type")
	}
	for _, opt := range []ParserOption{WithIssuer("a"), WithAudience("a"), WithSubject("a")} {
		p := NewParser(opt)
		if !ChecksRegisteredClaims(p) {
			t.Error("ChecksRegisteredClaims is false with an option set")
		}
		for _, ok := range []Claims{MapClaims{}, &RegisteredClaims{}, &embedValue{}, &embedPointer{}, &embedNested{}, embedValue{}, &nilEmbed{}} {
			if err := CheckClaimsType(p, ok); err != nil {
				t.Errorf("%T: %v", ok, err)
			}
		}
		for _, bad := range []Claims{&taggedOnly{}, &getterOnly{}} {
			err := CheckClaimsType(p, bad)
			if err == nil || !strings.Contains(err.Error(), "embed jwt.RegisteredClaims") {
				t.Errorf("%T: got %v", bad, err)
			}
		}
	}
}

// A nil pointer ABOVE RegisteredClaims (exported types: encoding/json cannot
// allocate an embedded pointer to an unexported struct): the claims struct embeds *Mid2 (depth
// 2) or *top3 -> *Mid3 (depth 3), the pointed-to struct embeds
// RegisteredClaims, and a token without registered claims leaves the first
// pointer nil. Treated exactly as a nil embedded *RegisteredClaims.
type Mid2 struct {
	RegisteredClaims
}

type nilAbove2 struct {
	*Mid2
	Role string `json:"role"`
}

type nilAbove2Own struct {
	*Mid2
	Role string `json:"role"`
}

func (c *nilAbove2Own) Valid() error { return nil }

type Mid3 struct {
	*Mid2
}

type nilAbove3 struct {
	*Mid3
	Role string `json:"role"`
}

type nilAbove3Own struct {
	*Mid3
	Role string `json:"role"`
}

func (c *nilAbove3Own) Valid() error { return nil }

func TestParseNilPointerAboveRegisteredClaims(t *testing.T) {
	payload := MapClaims{"role": "admin"}
	readers := map[string]struct {
		opt  ParserOption
		want error
	}{
		"issuer":   {WithIssuer("https://auth.example"), ErrInvalidIssuer},
		"subject":  {WithSubject("ada"), ErrInvalidSubject},
		"audience": {WithAudience("api"), ErrInvalidAudience},
	}
	others := map[string]ParserOption{
		"leeway": WithLeeway(time.Minute),
		"none":   WithValidMethods([]string{"HS256"}),
	}
	promoted := map[string]func() Claims{
		"depth 2": func() Claims { return &nilAbove2{} },
		"depth 3": func() Claims { return &nilAbove3{} },
	}
	own := map[string]func() Claims{
		"depth 2": func() Claims { return &nilAbove2Own{} },
		"depth 3": func() Claims { return &nilAbove3Own{} },
	}
	for dn, fresh := range promoted {
		t.Run("no own Valid, "+dn, func(t *testing.T) {
			all := map[string]ParserOption{}
			for n, r := range readers {
				all[n] = r.opt
			}
			for n, o := range others {
				all[n] = o
			}
			for n, opt := range all {
				t.Run(n, func(t *testing.T) {
					err := parseWith(t, opt, fresh(), payload)
					if err == nil || !isNilEmbeddedRefusal(err) {
						t.Fatalf("got %v, want the refusal with the reason", err)
					}
				})
			}
		})
	}
	for dn, fresh := range own {
		t.Run("own Valid, "+dn, func(t *testing.T) {
			for n, opt := range others {
				t.Run(n, func(t *testing.T) {
					if err := parseWith(t, opt, fresh(), payload); err != nil {
						t.Fatalf("refused, the struct's own Valid accepts it: %v", err)
					}
				})
			}
			for n, r := range readers {
				t.Run(n, func(t *testing.T) {
					err := parseWith(t, r.opt, fresh(), payload)
					if !errors.Is(err, r.want) || !strings.Contains(err.Error(), "the token has no registered claims (claims type ") || !strings.Contains(err.Error(), "has a nil pointer on the way to its RegisteredClaims)") {
						t.Fatalf("got %v, want %v as an absent claim", err, r.want)
					}
				})
			}
		})
	}
	// With the registered claims present the pointers are allocated, and
	// the checks and the leeway read through them.
	for dn, fresh := range promoted {
		t.Run("present, "+dn, func(t *testing.T) {
			full := MapClaims{"iss": "https://auth.example", "sub": "ada", "aud": "api", "exp": time.Now().Add(-30 * time.Second).Unix()}
			for n, r := range readers {
				if err := parseWith(t, r.opt, fresh(), full); !errors.Is(err, ErrTokenExpired) {
					t.Errorf("%s without leeway: got %v, want expired", n, err)
				}
			}
			if err := parseWith(t, WithLeeway(time.Minute), fresh(), full); err != nil {
				t.Errorf("inside the leeway: %v", err)
			}
			p := NewParser(WithLeeway(time.Minute), WithIssuer("https://auth.example"), WithAudience("api"), WithSubject("ada"))
			key := hmacKey()
			tok := mustSignToken(t, SigningMethodHS256, full, key)
			if _, err := p.ParseWithClaims(tok, fresh(), func(_ *Token) (any, error) { return key, nil }); err != nil {
				t.Errorf("all options, right values: %v", err)
			}
		})
	}
}

// The construction check reads the type, not the value: a typed nil template
// and a struct whose embedded pointers are nil are checked without touching
// them.
func TestCheckClaimsTypeReadsTheType(t *testing.T) {
	p := NewParser(WithIssuer("x"))
	for _, c := range []Claims{(*embedValue)(nil), (*embedPointer)(nil), &nilAbove2{}, &nilAbove3{}, (*nilAbove3)(nil), &embedPointer{}} {
		if err := CheckClaimsType(p, c); err != nil {
			t.Errorf("%T: %v", c, err)
		}
	}
	for _, c := range []Claims{(*taggedOnly)(nil), &taggedOnly{}} {
		if err := CheckClaimsType(p, c); err == nil || !strings.Contains(err.Error(), "embed jwt.RegisteredClaims") {
			t.Errorf("%T: got %v", c, err)
		}
	}
}
