package implicithead1770test

import (
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris"
)

// celeris#1777: field names on an HTTP/2 head are lowercase (RFC 9113 section 8.2.1).
// Every response path over h2c, per engine: a mixed-case name given through
// StreamWriter.WriteHeader (explicit, with CONTENT-LENGTH where it is valid, and merged
// with a mixed-case Context header), the implicit head of headers set with
// c.SetHeader("X-Mixed-Ctx", ...), the whole-response methods (Blob, String, JSON,
// Respond, NoContent) after c.SetHeader and c.AddHeader with mixed-case names. Asserted:
// every field name on the HEADERS frame is lowercase. Two paths are "raw" (the Context
// takes the key as given: SetHeaderTrust, and SetResponseHeaders, which middleware call
// with names that came from the Context): logged (H2CASE lines), not asserted.
func registerH2Names1770(s *celeris.Server, _ *rec1770) {
	mixed := func(c *celeris.Context) {
		c.SetHeader("X-Mixed-Ctx", "1")
		c.AddHeader("X-Added-Mixed", "2")
	}
	stream := func(first string) celeris.HandlerFunc {
		return func(c *celeris.Context) error {
			mixed(c)
			sw := c.StreamWriter()
			if sw == nil {
				return celeris.NewHTTPError(500, "no stream writer")
			}
			switch first {
			case "explicit":
				if err := sw.WriteHeader(200, [][2]string{{"Content-Type", "text/plain"}, {"X-Mixed", "3"}, {"CONTENT-LENGTH", "5"}}); err != nil {
					return err
				}
			case "merge":
				// a mixed-case name given, and the Context's mixed-case names merged
				if err := sw.WriteHeader(200, [][2]string{{"X-Given-Mixed", "4"}}); err != nil {
					return err
				}
			case "implicit":
			}
			if _, err := sw.Write([]byte(bodyHello1770)); err != nil {
				return err
			}
			return sw.Close()
		}
	}
	routes := map[string]celeris.HandlerFunc{
		"explicit": stream("explicit"),
		"merge":    stream("merge"),
		"implicit": stream("implicit"),
		"blob":     func(c *celeris.Context) error { mixed(c); return c.Blob(200, "text/plain", []byte("x")) },
		"string":   func(c *celeris.Context) error { mixed(c); return c.String(200, "x") },
		"json":     func(c *celeris.Context) error { mixed(c); return c.JSON(200, map[string]string{"k": "v"}) },
		"respond":  func(c *celeris.Context) error { mixed(c); return c.Respond(200, map[string]string{"k": "v"}) },
		"nocontent": func(c *celeris.Context) error {
			mixed(c)
			return c.NoContent(204)
		},
		// A Context header with a MIXED-CASE name (SetHeaderTrust documents that its key
		// must be lowercase: this is a violation of that contract, on purpose) that is
		// merged into a StreamWriter head, explicit or implicit: it reaches
		// WriteHeaderUse, which lowercases it (asserted).
		"merge-trust": func(c *celeris.Context) error {
			c.SetHeaderTrust("X-Trust-Mixed", "7")
			sw := c.StreamWriter()
			if err := sw.WriteHeader(200, [][2]string{{"X-Mixed-Case", "8"}}); err != nil {
				return err
			}
			_, _ = sw.Write([]byte(bodyHello1770))
			return sw.Close()
		},
		"implicit-trust": func(c *celeris.Context) error {
			c.SetHeaderTrust("X-Trust-Mixed", "7")
			sw := c.StreamWriter()
			_, _ = sw.Write([]byte(bodyHello1770))
			return sw.Close()
		},
		"merge-raw-setresponseheaders": func(c *celeris.Context) error {
			c.SetResponseHeaders([][2]string{{"X-Raw-Mixed", "6"}})
			sw := c.StreamWriter()
			if err := sw.WriteHeader(200, [][2]string{{"X-Mixed-Case", "8"}}); err != nil {
				return err
			}
			_, _ = sw.Write([]byte(bodyHello1770))
			return sw.Close()
		},
		// raw: the Context takes the names as given, and a whole-response head is
		// not scanned: logged, not asserted.
		"raw-trust": func(c *celeris.Context) error {
			c.SetHeaderTrust("X-Trust-Mixed", "5")
			return c.Blob(200, "text/plain", []byte("x"))
		},
		"raw-setresponseheaders": func(c *celeris.Context) error {
			c.SetResponseHeaders([][2]string{{"X-Raw-Mixed", "6"}})
			return c.Blob(200, "text/plain", []byte("x"))
		},
	}
	for name, h := range routes {
		s.GET("/h2n/"+name, h).Async()
	}
}

func TestH2FieldNamesLowercase1777(t *testing.T) {
	paths := []string{"explicit", "merge", "implicit", "merge-trust", "implicit-trust", "merge-raw-setresponseheaders", "blob", "string", "json", "respond", "nocontent", "raw-trust", "raw-setresponseheaders"}
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, registerH2Names1770)
			for _, name := range paths {
				t.Run(name, func(t *testing.T) {
					c := dialH2(t, srv.addr)
					c.get(1, "/h2n/"+name)
					ended := c.waitEnded(1, readTimeout1770)
					time.Sleep(30 * time.Millisecond)
					fs := c.stream(1)
					if !ended || len(fs) == 0 || fs[0].typ != http2.FrameHeaders {
						t.Fatalf("stream 1: ended %v frames %s", ended, describe1770(fs))
					}
					var upper []string
					for _, f := range fs[0].list {
						if f[0] != strings.ToLower(f[0]) {
							upper = append(upper, f[0])
						}
					}
					t.Logf("H2CASE %s %s: names with upper-case bytes %q; HEADERS %s", cell.name, name, upper, fs[0])
					if len(upper) > 0 && !strings.HasPrefix(name, "raw-") {
						t.Errorf("%s: upper-case field names on the HEADERS frame: %q", name, upper)
					}
					if name == "explicit" {
						if fs[0].fields["content-length"] != "5" && cell.engine != celeris.Std {
							t.Errorf("explicit: the lowercased content-length 5 is not on the frame: %s", fs[0])
						}
					}
				})
			}
		})
	}
}
