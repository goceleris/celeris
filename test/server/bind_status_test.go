package celeris_test

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// startStd runs a Std-engine server on a free port and returns its address.
func startStd(t *testing.T, cfg celeris.Config, setup func(*celeris.Server)) string {
	t.Helper()
	cfg.Engine = celeris.Std
	srv := celeris.New(cfg)
	setup(srv)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- srv.StartWithListenerAndContext(ctx, ln) }()
	t.Cleanup(func() { cancel(); <-done })
	deadline := time.Now().Add(10 * time.Second)
	for srv.Addr() == nil {
		select {
		case err := <-done:
			t.Fatalf("server did not start: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("server did not start")
		}
		time.Sleep(2 * time.Millisecond)
	}
	return srv.Addr().String()
}

func doReq(t *testing.T, method, url, ct, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if ct != "" {
		req.Header.Set("Content-Type", ct)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b)
}

// A binding or decode error a handler returns unchanged is answered 400, as
// NewHTTPError(400, ...) would be; a mistake of the server's own stays 500.
func TestBindErrorsReturnedFromAHandlerAreAnswered400(t *testing.T) {
	addr := startStd(t, celeris.Config{}, func(s *celeris.Server) {
		s.GET("/q", func(c *celeris.Context) error {
			var v struct {
				ID int `query:"id"`
			}
			return c.BindQuery(&v)
		})
		s.GET("/u/:id", func(c *celeris.Context) error {
			var v struct {
				ID int `param:"id"`
			}
			return c.BindParams(&v)
		})
		s.POST("/json", func(c *celeris.Context) error {
			var v struct{ A int }
			return c.Bind(&v)
		})
		s.POST("/bindjson", func(c *celeris.Context) error {
			var v struct{ A int }
			return c.BindJSON(&v)
		})
		s.POST("/xml", func(c *celeris.Context) error {
			var v struct{ A int }
			return c.BindXML(&v)
		})
		s.POST("/form", func(c *celeris.Context) error {
			var v struct {
				A int `form:"a" default:"1"`
			}
			return c.BindForm(&v)
		})
		s.POST("/all", func(c *celeris.Context) error {
			var v struct {
				A int `form:"a" default:"1"`
			}
			return c.BindAll(&v)
		})
		s.POST("/empty", func(c *celeris.Context) error {
			var v struct{ A int }
			return c.Bind(&v)
		})
		s.GET("/unsupported", func(c *celeris.Context) error {
			var v struct {
				M map[string]int `query:"m"`
			}
			return c.BindQuery(&v)
		})
		s.GET("/baddefault", func(c *celeris.Context) error {
			var v struct {
				N int `query:"n" default:"x"`
			}
			return c.BindQuery(&v)
		})
		s.GET("/ok", func(c *celeris.Context) error {
			var v struct {
				ID int `query:"id"`
			}
			if err := c.BindQuery(&v); err != nil {
				return err
			}
			return c.String(200, "ok")
		})
	})
	base := "http://" + addr
	const form = "application/x-www-form-urlencoded"
	cases := []struct {
		name, method, path, ct, body string
		want                         int
	}{
		{"query value", "GET", "/q?id=abc", "", "", 400},
		{"path value", "GET", "/u/abc", "", "", 400},
		{"json syntax", "POST", "/json", "application/json", `{`, 400},
		{"json type", "POST", "/json", "application/json", `{"A":"x"}`, 400},
		{"BindJSON", "POST", "/bindjson", "application/json", `{`, 400},
		{"xml", "POST", "/xml", "application/xml", `<a>`, 400},
		{"form body", "POST", "/form", form, "a=%zz", 400},
		{"form value", "POST", "/form", form, "a=x", 400},
		{"BindAll form body", "POST", "/all", form, "a=%zz", 400},
		{"empty body", "POST", "/empty", "application/json", "", 400},
		{"unsupported field type", "GET", "/unsupported?m=1", "", "", 500},
		{"bad default tag", "GET", "/baddefault", "", "", 500},
		{"good request", "GET", "/ok?id=1", "", "", 200},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, body := doReq(t, tc.method, base+tc.path, tc.ct, tc.body)
			if got != tc.want {
				t.Errorf("status = %d (%q), want %d", got, body, tc.want)
			}
		})
	}
}

// A body over MaxRequestBodySize is refused before the handler runs, with 413:
// binding does not turn it into a 400.
func TestBodyOverTheLimitKeeps413ThroughBind(t *testing.T) {
	addr := startStd(t, celeris.Config{MaxRequestBodySize: 64}, func(s *celeris.Server) {
		s.POST("/json", func(c *celeris.Context) error {
			var v struct{ A string }
			return c.Bind(&v)
		})
	})
	got, _ := doReq(t, "POST", "http://"+addr+"/json", "application/json",
		`{"A":"`+strings.Repeat("x", 200)+`"}`)
	if got != 413 {
		t.Errorf("status = %d, want 413", got)
	}
}

// A custom error handler sees the binding error as an HTTPError 400 with the
// BindError and the decoder error still reachable.
func TestCustomErrorHandlerSeesA400WithTheBindError(t *testing.T) {
	type seen struct {
		code int
		be   bool
	}
	ch := make(chan seen, 1)
	addr := startStd(t, celeris.Config{}, func(s *celeris.Server) {
		s.OnError(func(c *celeris.Context, err error) {
			var he *celeris.HTTPError
			var be *celeris.BindError
			code := 0
			if errors.As(err, &he) {
				code = he.Code
			}
			ch <- seen{code, errors.As(err, &be)}
			_ = c.String(418, "custom")
		})
		s.GET("/q", func(c *celeris.Context) error {
			var v struct {
				ID int `query:"id"`
			}
			return c.BindQuery(&v)
		})
	})
	got, body := doReq(t, "GET", "http://"+addr+"/q?id=abc", "", "")
	if got != 418 || body != "custom" {
		t.Fatalf("status = %d %q, want the custom handler's 418", got, body)
	}
	if s := <-ch; s.code != 400 || !s.be {
		t.Errorf("handler saw %+v, want code 400 and a reachable BindError", s)
	}
}
