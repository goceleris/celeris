package jwt

import (
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/middleware/jwt/internal/jwtparse"
)

// The cost of the claims snapshot in Context.Copy (celeris#1575): the same
// request copied without the middleware's values and with them (a token and
// map claims of 5 entries). Run without -race.
func BenchmarkCopyWithClaims1575(b *testing.B) {
	tok := signToken(jwtparse.MapClaims{"sub": "user-1234", "name": "Ann Example", "role": "admin",
		"iat": float64(time.Now().Unix()), "exp": float64(time.Now().Add(time.Hour).Unix())})
	for _, withJWT := range []bool{false, true} {
		name := "without"
		if withJWT {
			name = "with_token_and_claims"
		}
		b.Run(name, func(b *testing.B) {
			h := func(c *celeris.Context) error {
				var sink *celeris.RequestCopy
				b.ReportAllocs()
				for b.Loop() {
					sink = c.Copy()
				}
				_ = sink
				return nil
			}
			chain := []celeris.HandlerFunc{h}
			if withJWT {
				chain = []celeris.HandlerFunc{New(Config{SigningKey: testSecret}), h}
			}
			c, _ := celeristest.NewContext("GET", "/", celeristest.WithHeader("authorization", "Bearer "+tok),
				celeristest.WithHandlers(chain...))
			if err := c.Next(); err != nil {
				b.Fatal(err)
			}
			celeristest.ReleaseContext(c)
		})
	}
}
