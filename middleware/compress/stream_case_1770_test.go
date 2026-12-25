package compress

import (
	"bytes"
	"compress/gzip"
	"io"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// celeris#1770 (F6 of the read): a caller's Content-Length of any case is dropped
// by CompressedStream (the length of the compressed body is not the caller's).
// CompressedStream.WriteHeader stripped only the lowercase name, so "Content-Length"
// or "CONTENT-LENGTH" survived into the head, with the uncompressed length. Per engine
// (std, plus epoll on linux) and protocol (h1, h2c); logs F6LOG lines.
func TestCompressedStreamDropsContentLengthAnyCase1770(t *testing.T) {
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll)
	}
	names := []string{"content-length", "Content-Length", "CONTENT-LENGTH"}
	for _, eng := range engines {
		t.Run(eng.String(), func(t *testing.T) {
			r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
				s := celeris.New(celeris.Config{Engine: eng, Addr: addr, ShutdownTimeout: 2 * time.Second})
				s.GET("/:idx", func(c *celeris.Context) error {
					sw := c.StreamWriter()
					if sw == nil {
						return celeris.NewHTTPError(500, "no stream writer")
					}
					cs := NewCompressedStream(sw, "gzip")
					idx := int(c.Param("idx")[0] - '0')
					if err := cs.WriteHeader(200, [][2]string{{"content-type", "text/plain"}, {names[idx], "5"}}); err != nil {
						return err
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
				for idx, name := range names {
					t.Run(proto.name+"/"+name, func(t *testing.T) {
						resp, err := proto.client.Get("http://" + r.Addr + "/" + string(rune('0'+idx)))
						if err != nil {
							t.Logf("F6LOG %s %s caller %q: the request failed: %v", eng, proto.name, name, err)
							t.Errorf("request failed: %v", err)
							return
						}
						defer func() { _ = resp.Body.Close() }()
						raw, rerr := io.ReadAll(resp.Body)
						t.Logf("F6LOG %s %s caller %q: status %d, Content-Length %q (ContentLength %d), %d body bytes, read error %v",
							eng, proto.name, name, resp.StatusCode, resp.Header.Get("Content-Length"), resp.ContentLength, len(raw), rerr)
						if cl := resp.Header.Get("Content-Length"); cl == "5" {
							t.Errorf("the caller's content-length 5 is on the head of a compressed stream")
						}
						zr, err := gzip.NewReader(bytes.NewReader(raw))
						if err != nil {
							t.Errorf("not gzip: %v", err)
							return
						}
						got, err := io.ReadAll(zr)
						if err != nil || string(got) != payload1770 {
							t.Errorf("decoded %q err %v", got, err)
						}
					})
				}
			}
		})
	}
}
