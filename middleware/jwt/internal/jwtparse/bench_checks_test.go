package jwtparse

import (
	"testing"
	"time"
)

// benchUserClaims is a caller's own claims struct embedding RegisteredClaims.
type benchUserClaims struct {
	RegisteredClaims
	Role string `json:"role"`
}

// BenchmarkParseChecks measures a parse with WithIssuer, WithAudience and
// WithSubject set, so the three checks run on every iteration.
func BenchmarkParseChecks(b *testing.B) {
	secret := []byte("test-secret-key-32-bytes-long!!!")
	payload := MapClaims{
		"iss": "bench",
		"sub": "1234",
		"aud": "api",
		"exp": float64(time.Now().Add(time.Hour).Unix()),
	}
	token, err := SignToken(SigningMethodHS256, payload, secret)
	if err != nil {
		b.Fatal(err)
	}
	p := NewParser(WithValidMethods([]string{"HS256"}), WithIssuer("bench"), WithAudience("api"), WithSubject("1234"))
	keyFunc := func(_ *Token) (any, error) { return secret, nil }

	run := func(name string, fresh func() Claims) {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				if _, err := p.ParseWithClaims(token, fresh(), keyFunc); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	run("MapClaims", func() Claims { return MapClaims{} })
	run("RegisteredClaims", func() Claims { return &RegisteredClaims{} })
	// The caller's own struct. Refused on a parser that cannot read it, which
	// is why the benchmark checks the error only for the types above.
	b.Run("EmbeddedStruct", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, _ = p.ParseWithClaims(token, &benchUserClaims{}, keyFunc)
		}
	})
}
