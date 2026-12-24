package compress

import (
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
	"github.com/goceleris/celeris/middleware/cors"
)

// celeris#1770 and #1772: vary, like set-cookie, keeps both values when the
// caller and the Context each give one. cors in front sets Vary: Origin on the
// Context; CompressedStream's head names Vary: Accept-Encoding. The head of the
// stream carries both, on HTTP/1.1 and h2c, whether CompressedStream sends its own
// head (WriteHeader) or at its first Write. The union of the tokens of every
// vary field is asserted (a list on one line and two lines are the same); the
// cell logs which one the wire has.
func TestCompressedStreamKeepsContextVary1770(t *testing.T) {
	const origin = "http://vary.example"
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll)
	}
	for _, eng := range engines {
		t.Run(eng.String(), func(t *testing.T) {
			r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
				s := celeris.New(celeris.Config{Engine: eng, Addr: addr, ShutdownTimeout: 2 * time.Second})
				s.Use(cors.New(cors.Config{AllowOrigins: []string{origin}}))
				s.GET("/:enc/:first", func(c *celeris.Context) error {
					sw := c.StreamWriter()
					if sw == nil {
						return celeris.NewHTTPError(500, "no stream writer")
					}
					cs := NewCompressedStream(sw, c.Param("enc"))
					if cs == nil {
						return celeris.NewHTTPError(500, "no compressed stream")
					}
					if c.Param("first") == "header" {
						if err := cs.WriteHeader(200, [][2]string{{"content-type", "text/plain"}}); err != nil {
							return err
						}
					}
					if _, err := cs.Write([]byte(payload1770)); err != nil {
						return err
					}
					return cs.Close()
				})
				return s
			}, nativetest.Options[*celeris.Server]{})
			h1 := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}}
			var h2c http.Protocols
			h2c.SetUnencryptedHTTP2(true)
			h2 := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableCompression: true, Protocols: &h2c}}
			for _, proto := range []struct {
				name   string
				client *http.Client
			}{{"h1", h1}, {"h2c", h2}} {
				for _, enc := range []string{"gzip", "br"} {
					for _, first := range []string{"header", "write"} {
						t.Run(proto.name+"/"+enc+"/"+first, func(t *testing.T) {
							req, err := http.NewRequest("GET", "http://"+r.Addr+"/"+enc+"/"+first, nil)
							if err != nil {
								t.Fatal(err)
							}
							req.Header.Set("Origin", origin)
							resp, err := proto.client.Do(req)
							if err != nil {
								t.Fatalf("GET: %v", err)
							}
							defer func() { _ = resp.Body.Close() }()
							if resp.StatusCode != 200 {
								t.Fatalf("status %d", resp.StatusCode)
							}
							lines := resp.Header.Values("Vary")
							t.Logf("VARY on the wire (%s %s %s %s): %d field(s) %q", eng, proto.name, enc, first, len(lines), lines)
							tokens := map[string]int{}
							for _, l := range lines {
								for _, tok := range strings.Split(l, ",") {
									tokens[strings.ToLower(strings.TrimSpace(tok))]++
								}
							}
							for _, want := range []string{"origin", "accept-encoding"} {
								if tokens[want] != 1 {
									t.Errorf("vary token %q appears %d times, want once: %q", want, tokens[want], lines)
								}
							}
							if got := resp.Header.Get("Access-Control-Allow-Origin"); got != origin {
								t.Errorf("access-control-allow-origin %q, want %q", got, origin)
							}
							if got := resp.Header.Get("Content-Encoding"); got != enc {
								t.Errorf("content-encoding %q, want %q", got, enc)
							}
						})
					}
				}
			}
		})
	}
}
