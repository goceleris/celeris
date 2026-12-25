package compress

import (
	"io"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

// celeris#1770 with celeris#1766: a CompressedStream over a StreamWriter that is
// already closed (a Close that returned nil, or a response written whole before
// the take) sends no head of its own and reports what the StreamWriter reports:
// Write, Flush and Close return a nil error.
func TestCompressedStreamOverAClosedWriter1770(t *testing.T) {
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll)
	}
	type result struct {
		n                  int
		write, flush, clos error
	}
	for _, eng := range engines {
		for _, how := range []string{"closed", "written-whole"} {
			t.Run(eng.String()+"/"+how, func(t *testing.T) {
				got := make(chan result, 1)
				r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
					s := celeris.New(celeris.Config{Engine: eng, Addr: addr, ShutdownTimeout: 2 * time.Second})
					s.GET("/", func(c *celeris.Context) error {
						if how == "written-whole" {
							if err := c.String(200, "whole"); err != nil {
								return err
							}
						}
						sw := c.StreamWriter()
						if sw == nil {
							return celeris.NewHTTPError(500, "no stream writer")
						}
						if how == "closed" {
							if err := sw.Close(); err != nil {
								return err
							}
						}
						cs := NewCompressedStream(sw, "gzip")
						var res result
						res.n, res.write = cs.Write([]byte("late"))
						res.flush = cs.Flush()
						res.clos = cs.Close()
						got <- res
						return nil
					})
					return s
				}, nativetest.Options[*celeris.Server]{})
				client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
				resp, err := client.Get("http://" + r.Addr + "/")
				if err != nil {
					t.Fatalf("GET: %v", err)
				}
				defer func() { _ = resp.Body.Close() }()
				if _, err := io.ReadAll(resp.Body); err != nil {
					t.Fatalf("read: %v", err)
				}
				select {
				case res := <-got:
					if res.n != 4 || res.write != nil || res.flush != nil || res.clos != nil {
						t.Errorf("Write (%d, %v), Flush %v, Close %v; want (4, nil), nil, nil", res.n, res.write, res.flush, res.clos)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the handler did not report")
				}
			})
		}
	}
}
