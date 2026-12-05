package celeris_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/logger"
)

// What a logger middleware records for a handler returning a BindQuery error.
func TestProbe3LoggerStatusForBindError(t *testing.T) {
	got := make(chan int, 1)
	addr := startStd(t, celeris.Config{}, func(s *celeris.Server) {
		s.Use(logger.New(logger.Config{Done: func(_ *celeris.Context, _ time.Duration, st int) { got <- st }}))
		s.GET("/q", func(c *celeris.Context) error {
			var v struct {
				N int `query:"n"`
			}
			return c.BindQuery(&v)
		})
	})
	code, _ := doReq(t, "GET", "http://"+addr+"/q?n=x", "", "")
	t.Logf("client status %d, logger Done status %d", code, <-got)
}

// T4: ToHandler keeps headers set before the error, as the server path does.
func TestProbe3ToHandlerKeepsHeadersOnError(t *testing.T) {
	h := func(c *celeris.Context) error { c.SetHeader("x-a", "1"); return celeris.NewHTTPError(409, "c") }
	addr := startStd(t, celeris.Config{}, func(s *celeris.Server) { s.GET("/h", h) })
	res, err := http.Get("http://" + addr + "/h")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	srv := httptestRec(h)
	if res.Header.Get("x-a") != srv {
		t.Errorf("server x-a=%q, ToHandler x-a=%q", res.Header.Get("x-a"), srv)
	}
}

// A default applies only to a field that has a param, query, header or form
// tag: a field only the body can fill never gets it.
func TestProbe3DefaultNeedsASourceTag(t *testing.T) {
	addr := startStd(t, celeris.Config{}, func(s *celeris.Server) {
		s.POST("/d", func(c *celeris.Context) error {
			var v struct {
				P int `json:"p" default:"3"`
				Q int `json:"q"`
			}
			if err := c.BindAll(&v); err != nil {
				return err
			}
			return c.String(200, "%d", v.P)
		})
	})
	_, body := doReq(t, "POST", "http://"+addr+"/d", "application/json", `{"q":1}`)
	if strings.TrimSpace(body) != "0" {
		t.Errorf("P = %s, want 0: a json-only field has no source for a default to stand in for", body)
	}
}

// HEAD with a JSON body through BindAll.
func TestProbe3HeadWithBody(t *testing.T) {
	seen := make(chan int, 1)
	addr := startStd(t, celeris.Config{}, func(s *celeris.Server) {
		s.HEAD("/u/:id", func(c *celeris.Context) error {
			var v struct {
				ID int `param:"id" json:"id"`
			}
			err := c.BindAll(&v)
			seen <- v.ID
			return err
		})
	})
	code, _ := doReq(t, "HEAD", "http://"+addr+"/u/42", "application/json", `{"id":5}`)
	t.Logf("HEAD with body: status %d, ID %d", code, <-seen)
}

func httptestRec(h celeris.HandlerFunc) string {
	rec := newRec()
	celeris.ToHandler(h).ServeHTTP(rec, mustReq())
	return rec.Header().Get("x-a")
}
