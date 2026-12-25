package compress

import (
	"compress/gzip"
	"errors"
	"io"
	"net"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/andybalholm/brotli"

	"github.com/goceleris/celeris"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/nativetest"
	"github.com/goceleris/celeris/internal/probe"
)

// celeris#1770: a synchronous handler that detaches and defers the Close of its
// CompressedStream before done, so that Close runs after done. The handler has
// not returned yet, so the response has not ended: the compressed body and its
// trailer are sent whole, over HTTP/1.1 and HTTP/2, and Close returns nil.
func TestCompressedStreamClosedAfterDone1770(t *testing.T) {
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll)
		// Not built, not skipped, where this kernel has no io_uring cell: the
		// unit job counts skip lines.
		if p := probe.Probe(); p.IOUringTier >= celerisengine.High && p.ProvidedBuffers {
			engines = append(engines, celeris.IOUring, celeris.Adaptive)
		}
	}
	const payload = "compressed, then closed after done: "
	for _, eng := range engines {
		t.Run(eng.String(), func(t *testing.T) {
			closed := make(chan error, 1)
			r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
				s := celeris.New(celeris.Config{Engine: eng, Addr: addr, AsyncHandlers: true, ShutdownTimeout: 2 * time.Second})
				h := func(c *celeris.Context) (err error) {
					done := c.Detach()
					cs := NewCompressedStream(c.StreamWriter(), c.Param("enc"))
					defer func() { closed <- cs.Close() }()
					defer done()
					switch c.Param("first") {
					case "write":
						_, err = cs.Write([]byte(payload))
					case "head":
						if err = cs.WriteHeader(200, nil); err == nil {
							_, err = cs.Write([]byte(payload))
						}
					}
					return err
				}
				s.GET("/inline/:enc/:first", h)
				s.GET("/pool/:enc/:first", h).Async()
				return s
			}, nativetest.Options[*celeris.Server]{})
			h2c := new(http.Protocols)
			h2c.SetUnencryptedHTTP2(true)
			h2 := &http.Transport{Protocols: h2c, DisableCompression: true}
			defer h2.CloseIdleConnections()
			clients := map[string]*http.Client{
				"h1": {Timeout: 5 * time.Second, Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}},
				"h2": {Timeout: 5 * time.Second, Transport: h2},
			}
			for proto, client := range clients {
				for _, route := range []string{"inline", "pool"} {
					for _, enc := range []string{"gzip", "br"} {
						// "close": nothing is written before done.
						for _, first := range []string{"head", "write", "close"} {
							t.Run(proto+"/"+route+"/"+enc+"/"+first, func(t *testing.T) {
								want := ""
								if first != "close" {
									want = payload
								}
								bad, last := 0, ""
								for range 20 {
									resp, err := client.Get("http://" + r.Addr + "/" + route + "/" + enc + "/" + first)
									if err != nil {
										t.Fatalf("GET: %v", err)
									}
									var body []byte
									var zr io.Reader
									if enc == "br" {
										zr = brotli.NewReader(resp.Body)
									} else {
										zr, err = gzip.NewReader(resp.Body)
									}
									if err == nil {
										body, err = io.ReadAll(zr)
									}
									_ = resp.Body.Close()
									whole := err == nil && resp.Header.Get("Content-Encoding") == enc && string(body) == want
									if !whole {
										bad++
										last = resp.Header.Get("Content-Encoding") + " " + string(body)
										if err != nil {
											last += " " + err.Error()
										}
									}
									select {
									case err := <-closed:
										// An HTTP/1.1 client here asks to close, and may have
										// done so once it read the last chunk, before Close
										// asked the engine: Close then reports the closed
										// connection for a response that arrived whole.
										peerGone := proto == "h1" && whole && errors.Is(err, net.ErrClosed)
										if err != nil && !peerGone {
											t.Fatalf("Close after done = %v (body whole: %v)", err, whole)
										}
									case <-time.After(5 * time.Second):
										t.Fatal("the handler did not finish")
									}
								}
								if bad != 0 {
									t.Errorf("%d of 20 not whole, the last: %q", bad, last)
								}
							})
						}
					}
				}
			}
		})
	}
}
