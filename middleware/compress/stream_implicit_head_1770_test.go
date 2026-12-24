package compress

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/andybalholm/brotli"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// celeris#1770: a CompressedStream used without WriteHeader. The StreamWriter
// under it sends an implicit 200 head at its first call, with the Context's
// headers and no content-encoding; the compressed bytes then go out under a
// head that does not name the encoding. CompressedStream sends its own head
// (content-encoding, vary) first, so the implicit head is never reached under
// it: for each of Write, Flush and Close as the first call, the response names
// the encoding and decodes.

const payload1770 = "implicit head compressed body, repeated: " +
	"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestCompressedStreamWithoutWriteHeader1770(t *testing.T) {
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll)
	}
	for _, eng := range engines {
		t.Run(eng.String(), func(t *testing.T) {
			r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
				s := celeris.New(celeris.Config{Engine: eng, Addr: addr, ShutdownTimeout: 2 * time.Second})
				s.GET("/:enc/:first", func(c *celeris.Context) error {
					sw := c.StreamWriter()
					if sw == nil {
						return celeris.NewHTTPError(500, "no stream writer")
					}
					cs := NewCompressedStream(sw, c.Param("enc"))
					if cs == nil {
						return celeris.NewHTTPError(500, "no compressed stream")
					}
					switch c.Param("first") {
					case "write":
						if _, err := cs.Write([]byte(payload1770)); err != nil {
							return err
						}
					case "flush":
						if err := cs.Flush(); err != nil {
							return err
						}
						if _, err := cs.Write([]byte(payload1770)); err != nil {
							return err
						}
					case "close":
					}
					return cs.Close()
				})
				return s
			}, nativetest.Options[*celeris.Server]{})
			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}}
			for _, enc := range []string{"gzip", "br"} {
				for _, first := range []string{"write", "flush", "close"} {
					t.Run(enc+"/"+first, func(t *testing.T) {
						resp, err := client.Get("http://" + r.Addr + "/" + enc + "/" + first)
						if err != nil {
							t.Fatalf("GET: %v", err)
						}
						defer func() { _ = resp.Body.Close() }()
						raw, err := io.ReadAll(resp.Body)
						if err != nil {
							t.Fatalf("read: %v", err)
						}
						if resp.StatusCode != 200 {
							t.Errorf("status %d, want 200", resp.StatusCode)
						}
						if got := resp.Header.Get("Content-Encoding"); got != enc {
							t.Errorf("Content-Encoding %q, want %q (the compressed bytes went out under a head that does not name the encoding); headers %v", got, enc, resp.Header)
						}
						// The union of the tokens of every Vary line (a list on one line and
						// several lines mean the same).
						varyTokens := map[string]bool{}
						for _, l := range resp.Header.Values("Vary") {
							for _, tok := range strings.Split(l, ",") {
								varyTokens[strings.ToLower(strings.TrimSpace(tok))] = true
							}
						}
						if !varyTokens["accept-encoding"] {
							t.Errorf("Vary %q does not name Accept-Encoding", resp.Header.Values("Vary"))
						}
						var rd io.Reader
						switch enc {
						case "gzip":
							zr, err := gzip.NewReader(bytes.NewReader(raw))
							if err != nil {
								t.Fatalf("the body (%d bytes) is not gzip: %v", len(raw), err)
							}
							rd = zr
						default:
							rd = brotli.NewReader(bytes.NewReader(raw))
						}
						got, err := io.ReadAll(rd)
						if err != nil {
							t.Fatalf("decode: %v", err)
						}
						want := payload1770
						if first == "close" {
							want = ""
						}
						if string(got) != want {
							t.Errorf("decoded %q, want %q", got, want)
						}
					})
				}
			}
		})
	}
}
