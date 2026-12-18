package jwt

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
	"github.com/goceleris/celeris/middleware/jwt/internal/jwtparse"
)

// celeris#1575: a Copy holds clones of the token and the map claims, not the
// pooled objects. Request 1 takes a Copy; then other identities go through the
// same middleware, drawing the token and claims pools, while a goroutine keeps
// reading the copy (under -race). It reads request 1's claims every time.
func TestCopyHoldsItsOwnClaimsWhileThePoolsServeOthers1575(t *testing.T) {
	mw := New(Config{SigningKey: testSecret})
	exp := float64(time.Now().Add(time.Hour).Unix())
	run := func(id string, h celeris.HandlerFunc) {
		tok := signToken(jwtparse.MapClaims{"sub": id, "exp": exp})
		c, _ := celeristest.NewContext("GET", "/", celeristest.WithHeader("authorization", "Bearer "+tok),
			celeristest.WithHandlers(mw, h))
		if err := c.Next(); err != nil {
			t.Errorf("%s: %v", id, err)
		}
		celeristest.ReleaseContext(c)
	}
	var cp *celeris.RequestCopy
	var origToken *jwtparse.Token
	var origClaims jwtparse.MapClaims
	var raw string
	run("owner-1", func(c *celeris.Context) error {
		origToken = TokenFromContext(c)
		origClaims, _ = ClaimsFromContext[jwtparse.MapClaims](c)
		raw = origToken.Raw + ""
		cp = c.Copy()
		return c.NoContent(204)
	})
	tok, _ := cp.Get(TokenKey)
	claims, _ := cp.Get(ClaimsKey)
	if tok == any(origToken) || fmt.Sprintf("%p", claims) == fmt.Sprintf("%p", origClaims) {
		t.Fatal("the copy holds the pooled token or claims, not clones")
	}
	stop := make(chan struct{})
	var bad []string
	var mu sync.Mutex
	var reader sync.WaitGroup
	reader.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
			}
			tv, _ := cp.Get(TokenKey)
			cv, _ := cp.Get(ClaimsKey)
			tk, _ := tv.(*jwtparse.Token)
			cm, _ := cv.(jwtparse.MapClaims)
			if tk == nil || cm == nil || cm["sub"] != "owner-1" || tk.Raw != raw || !tk.Valid ||
				tk.Claims.(jwtparse.MapClaims)["sub"] != "owner-1" {
				mu.Lock()
				bad = append(bad, fmt.Sprintf("token %v claims %v", tk, cm))
				mu.Unlock()
				return
			}
		}
	})
	var churn sync.WaitGroup
	for g := range 4 {
		churn.Go(func() {
			for i := range 200 {
				run(fmt.Sprintf("other-%d-%d", g, i), func(c *celeris.Context) error { return c.NoContent(204) })
			}
		})
	}
	churn.Wait()
	close(stop)
	reader.Wait()
	if len(bad) > 0 {
		t.Fatalf("the copy read another request's values: %v", bad[0])
	}
}
