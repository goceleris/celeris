package compress

import (
	"errors"
	"io"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// celeris#1770: `defer cs.Close(); defer done()` runs done first. The trailer
// that Close writes after it is refused, and Close says so: the response was
// ended without it.
func TestCompressedStreamCloseAfterDone1770(t *testing.T) {
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll)
	}
	for _, eng := range engines {
		t.Run(eng.String(), func(t *testing.T) {
			closed := make(chan error, 1)
			r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
				s := celeris.New(celeris.Config{Engine: eng, Addr: addr, ShutdownTimeout: 2 * time.Second})
				s.GET("/:enc", func(c *celeris.Context) error {
					done := c.Detach()
					cs := NewCompressedStream(c.StreamWriter(), c.Param("enc"))
					finished := make(chan struct{})
					go func() {
						defer close(finished)
						var err error
						defer func() { closed <- err }()
						defer func() { err = cs.Close() }()
						defer done()
						_, _ = cs.Write([]byte("hello"))
					}()
					<-finished
					return nil
				})
				return s
			}, nativetest.Options[*celeris.Server]{})
			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableCompression: true, DisableKeepAlives: true}}
			for _, enc := range []string{"gzip", "br"} {
				resp, err := client.Get("http://" + r.Addr + "/" + enc)
				if err != nil {
					t.Fatalf("GET: %v", err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				select {
				case err := <-closed:
					if !errors.Is(err, celeris.ErrStreamEnded) {
						t.Errorf("%s: Close after done = %v, want ErrStreamEnded", enc, err)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the handler did not finish")
				}
			}
		})
	}
}
