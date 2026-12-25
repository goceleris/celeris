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

// celeris#1770 (round 9 (6)): a CompressedStream whose first call is Close (nothing
// written: ensureHead sends an explicit head, then the compressor writes its empty
// stream and the StreamWriter closes) is a WELL FORMED response on every engine
// and protocol: 200, content-encoding, vary naming accept-encoding, no
// content-length, a body that decodes to nothing, and a clean end (the client's read
// returns no error: on HTTP/1.1 the chunked terminator was present, on h2c
// END_STREAM). Logs CLOSEFIRST lines with the framing.
func TestCompressedStreamCloseFirstWellFormed1770(t *testing.T) {
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll)
	}
	for _, eng := range engines {
		t.Run(eng.String(), func(t *testing.T) {
			r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
				s := celeris.New(celeris.Config{Engine: eng, Addr: addr, ShutdownTimeout: 2 * time.Second})
				s.GET("/:enc", func(c *celeris.Context) error {
					sw := c.StreamWriter()
					if sw == nil {
						return celeris.NewHTTPError(500, "no stream writer")
					}
					cs := NewCompressedStream(sw, c.Param("enc"))
					if cs == nil {
						return celeris.NewHTTPError(500, "no compressed stream")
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
					t.Run(proto.name+"/"+enc, func(t *testing.T) {
						resp, err := proto.client.Get("http://" + r.Addr + "/" + enc)
						if err != nil {
							t.Fatalf("GET: %v", err)
						}
						defer func() { _ = resp.Body.Close() }()
						raw, rerr := io.ReadAll(resp.Body)
						t.Logf("CLOSEFIRST %s %s %s: status %d, Content-Encoding %q, Vary %q, Content-Length %q, TransferEncoding %v, ContentLength %d, %d body bytes, read error %v",
							eng, proto.name, enc, resp.StatusCode, resp.Header.Get("Content-Encoding"), resp.Header.Values("Vary"), resp.Header.Get("Content-Length"), resp.TransferEncoding, resp.ContentLength, len(raw), rerr)
						if resp.StatusCode != 200 {
							t.Errorf("status %d, want 200", resp.StatusCode)
						}
						if rerr != nil {
							t.Errorf("the response did not end cleanly: %v", rerr)
						}
						if got := resp.Header.Get("Content-Encoding"); got != enc {
							t.Errorf("Content-Encoding %q, want %q", got, enc)
						}
						vary := false
						for _, l := range resp.Header.Values("Vary") {
							for _, tok := range strings.Split(l, ",") {
								if strings.EqualFold(strings.TrimSpace(tok), "accept-encoding") {
									vary = true
								}
							}
						}
						if !vary {
							t.Errorf("Vary %q does not name Accept-Encoding", resp.Header.Values("Vary"))
						}
						if eng != celeris.Std && resp.Header.Get("Content-Length") != "" && proto.name == "h1" {
							t.Errorf("a chunked native head carries Content-Length %q", resp.Header.Get("Content-Length"))
						}
						var got []byte
						var derr error
						if enc == "gzip" {
							zr, err := gzip.NewReader(bytes.NewReader(raw))
							if err != nil {
								t.Fatalf("not a gzip stream (%d bytes): %v", len(raw), err)
							}
							got, derr = io.ReadAll(zr)
						} else {
							got, derr = io.ReadAll(brotli.NewReader(bytes.NewReader(raw)))
						}
						if derr != nil || len(got) != 0 {
							t.Errorf("decoded %q, error %v: want an empty body", got, derr)
						}
					})
				}
			}
		})
	}
}
