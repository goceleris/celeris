package jwt_test

import (
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/middleware/jwt"
)

// The claims contract for a token that carries no registered claims (#1624).
// These tests pin today's decisions so that nobody changes them by accident:
//
//   - a struct that embeds *RegisteredClaims (or reaches it through another
//     pointer) and has no Valid of its own refuses the token with a 401 that
//     says what the token lacks and how to accept such tokens;
//   - its by-value twin accepts the same token, and the handler reads zero
//     registered claims;
//   - a struct with a Valid of its own keeps its own answer: one that refuses
//     on the nil pointer refuses, and one that cannot run on the nil pointer
//     (including one that panics with a value whose printing panics again)
//     gets the same 401 as the first case.

type contractPtr struct {
	*jwt.RegisteredClaims
	Role string `json:"role"`
}

type contractVal struct {
	jwt.RegisteredClaims
	Role string `json:"role"`
}

// ContractMid sits between the caller's struct and RegisteredClaims.
type ContractMid struct {
	jwt.RegisteredClaims
}

type contractPtrAbove struct {
	*ContractMid
	Role string `json:"role"`
}

type contractValAbove struct {
	ContractMid
	Role string `json:"role"`
}

// contractRefuseNil has a Valid of its own, with a value receiver, that
// refuses a token without registered claims on purpose.
type contractRefuseNil struct {
	*jwt.RegisteredClaims
	Role string `json:"role"`
}

var errContractNoRegistered = errors.New("own Valid: no registered claims")

func (c contractRefuseNil) Valid() error {
	if c.RegisteredClaims == nil {
		return errContractNoRegistered
	}
	return c.RegisteredClaims.Valid()
}

// ContractOwnMid declares a Valid of its own; the caller's struct reaches it
// through a pointer, so with a token without registered claims that Valid
// runs on a nil receiver and cannot complete.
type ContractOwnMid struct {
	*jwt.RegisteredClaims
}

func (m *ContractOwnMid) Valid() error {
	if m.RegisteredClaims == nil {
		return errContractNoRegistered
	}
	return m.RegisteredClaims.Valid()
}

type contractOuterOwn struct {
	*ContractOwnMid
	Role string `json:"role"`
}

// contractBoom is a panic value whose Error panics again with another
// contractBoom: printing it (fmt's %v) panics a second time. contractBoomCalls
// counts how often its Error runs.
type contractBoom struct{}

var contractBoomCalls int

func (contractBoom) Error() string {
	contractBoomCalls++
	panic(contractBoom{})
}

// contractOwnBoom has a Valid of its own that panics with a contractBoom on
// the nil pointer.
type contractOwnBoom struct {
	*jwt.RegisteredClaims
	Role string `json:"role"`
}

func (c *contractOwnBoom) Valid() error {
	if c.RegisteredClaims == nil {
		panic(contractBoom{})
	}
	return c.RegisteredClaims.Valid()
}

// isNilEmbeddedRefusal reports whether err carries the refusal of a token
// without registered claims by a claims type whose Valid cannot run on the nil
// pointer: it names what the token lacks and the remedy, not a panic.
func isNilEmbeddedRefusal(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "the token carries no registered claims: claims type ") &&
		strings.Contains(msg, " embeds RegisteredClaims through a pointer, which stays nil for such a token") &&
		strings.Contains(msg, "embed RegisteredClaims by value or give ") &&
		strings.Contains(msg, " a Valid of its own that does not read through the nil pointer") &&
		!strings.Contains(msg, "panic")
}

// serveNoRegistered sends a validly signed token that carries no registered
// claim and returns the response, the error and the claims the handler saw.
func serveNoRegistered(t *testing.T, factory func() jwt.Claims, opts []jwt.ParserOption) (*celeristest.ResponseRecorder, jwt.Claims, error) {
	t.Helper()
	tok, err := jwt.SignToken(jwt.SigningMethodHS256, jwt.MapClaims{"role": "admin"}, claimsSecret)
	if err != nil {
		t.Fatal(err)
	}
	var seen jwt.Claims
	handler := func(c *celeris.Context) error {
		seen, _ = jwt.ClaimsFromContext[jwt.Claims](c)
		return c.NoContent(204)
	}
	cfg := jwt.Config{SigningKey: claimsSecret, ClaimsFactory: factory, ParseOptions: opts}
	ctx, rec := celeristest.NewContextT(t, "GET", "/",
		celeristest.WithHandlers(jwt.New(cfg), handler),
		celeristest.WithHeader("authorization", "Bearer "+tok),
	)
	err = ctx.Next()
	return rec, seen, err
}

// noClaimOptions are the option sets that ask for no claim.
var noClaimOptions = map[string][]jwt.ParserOption{
	"no option": nil,
	"leeway":    {jwt.WithLeeway(time.Minute)},
}

func want401(t *testing.T, err error) {
	t.Helper()
	var he *celeris.HTTPError
	if !errors.As(err, &he) || he.Code != 401 {
		t.Fatalf("got %v, want a 401 HTTPError", err)
	}
	if !errors.Is(err, jwt.ErrTokenInvalid) || !errors.Is(err, celeris.ErrUnauthorized) {
		t.Errorf("error %v should match jwt.ErrTokenInvalid and celeris.ErrUnauthorized", err)
	}
	for _, other := range []error{jwt.ErrJWTExpired, jwt.ErrJWTMalformed, jwt.ErrInvalidIssuer, jwt.ErrInvalidAudience, jwt.ErrInvalidSubject} {
		if errors.Is(err, other) {
			t.Errorf("error %v should not match %v", err, other)
		}
	}
}

func TestNoRegisteredClaimsPointerRefusesValueAccepts(t *testing.T) {
	pairs := []struct {
		name     string
		ptr, val func() jwt.Claims
	}{
		{"embedded *RegisteredClaims", func() jwt.Claims { return &contractPtr{} }, func() jwt.Claims { return &contractVal{} }},
		{"pointer above RegisteredClaims", func() jwt.Claims { return &contractPtrAbove{} }, func() jwt.Claims { return &contractValAbove{} }},
	}
	for _, p := range pairs {
		for on, opts := range noClaimOptions {
			t.Run(p.name+"/"+on+"/pointer refuses", func(t *testing.T) {
				_, _, err := serveNoRegistered(t, p.ptr, opts)
				want401(t, err)
				if !isNilEmbeddedRefusal(err) {
					t.Errorf("error does not say what the token lacks and how to accept it: %v", err)
				}
			})
			t.Run(p.name+"/"+on+"/by value accepts", func(t *testing.T) {
				rec, seen, err := serveNoRegistered(t, p.val, opts)
				if err != nil || rec.StatusCode != 204 {
					t.Fatalf("got %v, status %d, want 204", err, rec.StatusCode)
				}
				rc, ok := registeredOfValueShape(seen)
				if !ok || !reflect.DeepEqual(rc, jwt.RegisteredClaims{}) {
					t.Errorf("handler read %+v (ok %v), want zero registered claims", rc, ok)
				}
			})
		}
	}
}

func registeredOfValueShape(c jwt.Claims) (jwt.RegisteredClaims, bool) {
	switch v := c.(type) {
	case *contractVal:
		return v.RegisteredClaims, true
	case *contractValAbove:
		return v.RegisteredClaims, true
	}
	return jwt.RegisteredClaims{}, false
}

func TestNoRegisteredClaimsOwnValidKeeps401(t *testing.T) {
	for on, opts := range noClaimOptions {
		t.Run("own Valid refuses on nil/"+on, func(t *testing.T) {
			_, _, err := serveNoRegistered(t, func() jwt.Claims { return &contractRefuseNil{} }, opts)
			want401(t, err)
			if !errors.Is(err, errContractNoRegistered) || isNilEmbeddedRefusal(err) {
				t.Errorf("got %v, want the struct's own refusal", err)
			}
		})
		t.Run("own Valid behind a pointer/"+on, func(t *testing.T) {
			_, _, err := serveNoRegistered(t, func() jwt.Claims { return &contractOuterOwn{} }, opts)
			want401(t, err)
			if !isNilEmbeddedRefusal(err) {
				t.Errorf("error does not say what the token lacks and how to accept it: %v", err)
			}
		})
	}
}

// An own Valid that panics with a value whose printing panics again gets the
// 401 too: the recovered value is never printed, so no second panic leaves
// the middleware and the value's Error never runs. (v1.5.x and main before
// #1624 printed the recovered value with %v; with this value that print
// panicked again and the panic left ParseWithClaims and jwt.New.)
func TestNoRegisteredClaimsOwnValidPanicValueIsNotPrinted(t *testing.T) {
	opts := map[string][]jwt.ParserOption{
		"no option": nil,
		"leeway":    {jwt.WithLeeway(time.Minute)},
		"issuer":    {jwt.WithIssuer("https://auth.example")},
	}
	for on, o := range opts {
		t.Run(on, func(t *testing.T) {
			contractBoomCalls = 0
			var (
				err     error
				seen    jwt.Claims
				escaped string
			)
			func() {
				defer func() {
					if r := recover(); r != nil {
						escaped = fmt.Sprintf("%T", r) // never %v: printing it panics
					}
				}()
				_, seen, err = serveNoRegistered(t, func() jwt.Claims { return &contractOwnBoom{} }, o)
			}()
			if escaped != "" {
				t.Fatalf("a panic of type %s left the middleware, want a 401", escaped)
			}
			if seen != nil {
				t.Fatal("the handler was reached")
			}
			want401(t, err)
			if !isNilEmbeddedRefusal(err) {
				t.Errorf("error does not say what the token lacks and how to accept it: %v", err)
			}
			if contractBoomCalls != 0 {
				t.Errorf("the recovered value's Error ran %d times, want 0", contractBoomCalls)
			}
		})
	}
}
