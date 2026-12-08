package session

import (
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// The cost of the session snapshot in Context.Copy (celeris#1575): the same
// request copied without the session and with one of 5 data entries. Run
// without -race.
func BenchmarkCopyWithSession1575(b *testing.B) {
	for _, withSession := range []bool{false, true} {
		name := "without"
		if withSession {
			name = "with_session_5_entries"
		}
		b.Run(name, func(b *testing.B) {
			h := func(c *celeris.Context) error {
				if s := FromContext(c); s != nil {
					s.Set("user", "user-1234")
					s.Set("role", "admin")
					s.Set("cart", 3)
					s.Set("theme", "dark")
				}
				var sink *celeris.RequestCopy
				b.ReportAllocs()
				for b.Loop() {
					sink = c.Copy()
				}
				_ = sink
				return nil
			}
			chain := []celeris.HandlerFunc{h}
			if withSession {
				chain = []celeris.HandlerFunc{New(Config{Store: NewMemoryStore(), Extractor: HeaderExtractor("x-session")}), h}
			}
			c, _ := celeristest.NewContext("GET", "/", celeristest.WithHandlers(chain...))
			if err := c.Next(); err != nil {
				b.Fatal(err)
			}
			celeristest.ReleaseContext(c)
		})
	}
}
