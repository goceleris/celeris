package session

import (
	"fmt"
	"io"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// Two session middleware on one route (an application session and a flash or
// admin one, with their own cookie names and stores) each have their store
// hold the session before the response that carries its cookie can leave.
func TestTwoSessionMiddlewareSavedBeforeResponseLeaves(t *testing.T) {
	engines := matrixEngines()
	if testing.Short() {
		engines = engines[:1]
	}
	for _, e := range engines {
		for _, h2 := range []bool{false, true} {
			for _, async := range []bool{false, true} {
				if testing.Short() && (h2 || async) {
					continue
				}
				name := fmt.Sprintf("%s/h2=%v/async=%v", engineName(e), h2, async)
				t.Run(name, func(t *testing.T) {
					outerSt, innerSt := newLeakStore(200*time.Millisecond), newLeakStore(200*time.Millisecond)
					cfg := celeris.Config{Engine: e, Workers: 2, Protocol: celeris.HTTP1}
					if h2 {
						cfg.Protocol = celeris.H2C
					}
					base := startServerWith(t, cfg, func(s *celeris.Server) {
						s.Use(New(Config{Store: outerSt, CookieName: "outer"}))
						s.Use(func(c *celeris.Context) error {
							c.Set("outer", FromContext(c))
							return c.Next()
						})
						s.Use(New(Config{Store: innerSt, CookieName: "inner"}))
						r := s.GET("/w", func(c *celeris.Context) error {
							o, _ := c.Get("outer")
							o.(*Session).Set("cart", "1")
							FromContext(c).Set("flash", "hi")
							return c.String(200, "ok")
						})
						if async {
							r.Async()
						}
					})
					resp, err := matrixClient(t, h2).Get(base + "/w")
					if err != nil {
						t.Fatal(err)
					}
					var oid, iid string
					for _, v := range resp.Header.Values("Set-Cookie") {
						var name, rest string
						for i := 0; i < len(v); i++ {
							if v[i] == '=' {
								name, rest = v[:i], v[i+1:]
								break
							}
						}
						for i := 0; i < len(rest); i++ {
							if rest[i] == ';' {
								rest = rest[:i]
								break
							}
						}
						switch name {
						case "outer":
							oid = rest
						case "inner":
							iid = rest
						}
					}
					outerHeld, innerHeld := oid != "" && outerSt.has(oid), iid != "" && innerSt.has(iid)
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					if oid == "" || iid == "" {
						t.Fatalf("cookies missing: outer %q inner %q", oid, iid)
					}
					if !outerHeld {
						t.Error("the outer session cookie reached the client before the outer store held it")
					}
					if !innerHeld {
						t.Error("the inner session cookie reached the client before the inner store held it")
					}
				})
			}
		}
	}
}
