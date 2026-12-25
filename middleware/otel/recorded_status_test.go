package otel

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
	"github.com/goceleris/celeris/middleware/recovery"
)

// A request whose handler returned an error is traced with the status it is
// answered with, not with 200.
func TestRecordedStatusAfterAnError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want int
	}{
		{"error", errors.New("boom"), 500},
		{"http404", celeris.NewHTTPError(404, "nope"), 404},
		{"wrapped404", fmt.Errorf("w: %w", celeris.NewHTTPError(404, "nope")), 404},
		{"emptybody", celeris.ErrEmptyBody, 400},
		// A nil err is a panic, which recovery answers.
		{"panic", nil, 500},
	}
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll)
	}
	for _, eng := range engines {
		t.Run(eng.String(), func(t *testing.T) {
			tp, exp := newTestTP()
			srv := nativetest.StartAddr(t, func(addr string) *celeris.Server {
				s := celeris.New(celeris.Config{Engine: eng, Addr: addr, ShutdownTimeout: time.Second})
				s.Use(New(Config{TracerProvider: tp}), recovery.New(recovery.Config{DisableLogStack: true}))
				handler := func(err error) celeris.HandlerFunc {
					return func(*celeris.Context) error {
						if err == nil {
							panic("boom")
						}
						return err
					}
				}
				for _, tc := range cases {
					s.GET("/plain/"+tc.name, handler(tc.err)).Async()
					s.GET("/detached/"+tc.name, func(c *celeris.Context) error {
						done := c.Detach()
						defer done()
						return handler(tc.err)(c)
					}).Async()
				}
				return s
			}, nativetest.Options[*celeris.Server]{})
			for _, mode := range []string{"plain", "detached"} {
				for _, tc := range cases {
					path := "/" + mode + "/" + tc.name
					exp.Reset()
					resp, err := (&http.Client{Timeout: 5 * time.Second}).Get("http://" + srv.Addr + path)
					if err != nil {
						t.Fatalf("%s: %v", path, err)
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					got := int64(-1)
					for _, span := range exp.GetSpans() {
						for _, a := range span.Attributes {
							if string(a.Key) == "http.response.status_code" {
								got = a.Value.AsInt64()
							}
						}
					}
					if got != int64(tc.want) {
						t.Errorf("%s: answered %d, traced %d, want %d", path, resp.StatusCode, got, tc.want)
					}
				}
			}
		})
	}
}
