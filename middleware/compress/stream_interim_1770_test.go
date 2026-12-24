package compress

import (
	"compress/gzip"
	"io"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// celeris#1770: an interim head is not the final one. After
// CompressedStream.WriteHeader(103) the next Write sends the compressed head,
// so the 200 names the encoding of its body.
func TestCompressedStreamAfterInterimHead1770(t *testing.T) {
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll)
	}
	for _, eng := range engines {
		t.Run(eng.String(), func(t *testing.T) {
			r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
				s := celeris.New(celeris.Config{Engine: eng, Addr: addr, ShutdownTimeout: 2 * time.Second})
				s.GET("/", func(c *celeris.Context) error {
					cs := NewCompressedStream(c.StreamWriter(), "gzip")
					if err := cs.WriteHeader(103, [][2]string{{"link", "</a.css>; rel=preload"}}); err != nil {
						return err
					}
					if _, err := cs.Write([]byte(payload1770)); err != nil {
						return err
					}
					return cs.Close()
				})
				return s
			}, nativetest.Options[*celeris.Server]{})
			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}}
			resp, err := client.Get("http://" + r.Addr + "/")
			if err != nil {
				t.Fatalf("GET: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if got := resp.Header.Values("Content-Encoding"); resp.StatusCode != 200 || len(got) != 1 || got[0] != "gzip" {
				t.Fatalf("status %d, Content-Encoding %q", resp.StatusCode, got)
			}
			zr, err := gzip.NewReader(resp.Body)
			if err != nil {
				t.Fatalf("gzip: %v", err)
			}
			body, err := io.ReadAll(zr)
			if err != nil || string(body) != payload1770 {
				t.Errorf("body of %d bytes, %v", len(body), err)
			}
		})
	}
}
