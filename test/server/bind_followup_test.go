package celeris_test

import (
	"bytes"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// ToHandler answers a returned error as the celeris server does: an HTTPError
// with its code and message, a binding error with 400, anything else with 500.
func TestToHandlerAnswersAReturnedErrorLikeTheServer(t *testing.T) {
	cases := []struct {
		name     string
		method   string
		target   string
		h        celeris.HandlerFunc
		wantCode int
		wantBody string
	}{
		{"HTTPError", "GET", "/", func(*celeris.Context) error {
			return celeris.NewHTTPError(404, "no such thing")
		}, 404, "no such thing"},
		{"wrapped HTTPError", "GET", "/", func(*celeris.Context) error {
			return fmt.Errorf("lookup: %w", celeris.NewHTTPError(409, "conflict"))
		}, 409, "conflict"},
		{"BindError", "GET", "/?id=abc", func(c *celeris.Context) error {
			var v struct {
				ID int `query:"id"`
			}
			return c.BindQuery(&v)
		}, 400, `celeris: invalid query parameter "id"`},
		{"decode error", "POST", "/", func(c *celeris.Context) error {
			var v struct{ A int }
			return c.Bind(&v)
		}, 400, "celeris: invalid JSON request body"},
		{"empty body", "POST", "/", func(c *celeris.Context) error {
			var v struct{ A int }
			return c.Bind(&v)
		}, 400, celeris.ErrEmptyBody.Error()},
		{"plain error", "GET", "/", func(*celeris.Context) error {
			return errors.New("database is down")
		}, 500, "Internal Server Error"},
		{"panic is untouched", "GET", "/", func(*celeris.Context) error {
			panic("boom")
		}, 500, "Internal Server Error"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var body *strings.Reader
			if tc.name == "decode error" {
				body = strings.NewReader("{")
			} else {
				body = strings.NewReader("")
			}
			req := httptest.NewRequest(tc.method, tc.target, body)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			celeris.ToHandler(tc.h).ServeHTTP(rec, req)
			if rec.Code != tc.wantCode {
				t.Errorf("status = %d, want %d", rec.Code, tc.wantCode)
			}
			if got := strings.TrimSpace(rec.Body.String()); got != tc.wantBody {
				t.Errorf("body = %q, want %q", got, tc.wantBody)
			}
		})
	}
}

// A query string with a pair that does not decode is an error for the binder;
// the getters stay lenient.
func TestBindQueryReturnsTheErrorOfAMalformedQueryString(t *testing.T) {
	type req struct {
		Page int `query:"page" default:"1"`
	}
	for _, target := range []string{"/x?id=%zz&page=3", "/x?page=3&id=%zz", "/x?page=3;a=1", "/x?page=%"} {
		t.Run(target, func(t *testing.T) {
			for name, bind := range map[string]func(*celeris.Context, any) error{
				"BindQuery": func(c *celeris.Context, v any) error { return c.BindQuery(v) },
				"BindAll":   func(c *celeris.Context, v any) error { return c.BindAll(v) },
			} {
				ctx, _ := celeristest.NewContextT(t, "GET", target)
				var got req
				if err := bind(ctx, &got); statusOf(err) != 400 {
					t.Errorf("%s: err = %v (page %d), want a 400", name, err, got.Page)
				}
			}
			// The error is kept, not lost to a getter that parsed first.
			ctx, _ := celeristest.NewContextT(t, "GET", target)
			_ = ctx.QueryValues("page")
			var got req
			if err := ctx.BindQuery(&got); statusOf(err) != 400 {
				t.Errorf("after a getter: err = %v, want a 400", err)
			}
		})
	}
}

func TestQueryGettersStayLenientOnAMalformedQueryString(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?id=%zz&page=3")
	if got := ctx.QueryValues("page"); len(got) != 1 || got[0] != "3" {
		t.Errorf("QueryValues(page) = %v, want [3]", got)
	}
	if got := ctx.Query("page"); got != "3" {
		t.Errorf("Query(page) = %q, want 3", got)
	}
}

func TestBindQueryGoodQueryStringsStillBind(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?page=3&q=a%20b+c")
	var got struct {
		Page int    `query:"page"`
		Q    string `query:"q"`
	}
	if err := ctx.BindQuery(&got); err != nil || got.Page != 3 || got.Q != "a b c" {
		t.Fatalf("got %+v, err = %v", got, err)
	}
}

func TestBindQueryErrorOfAMalformedQueryStringIs400OverARealServer(t *testing.T) {
	addr := startStd(t, celeris.Config{}, func(s *celeris.Server) {
		s.GET("/q", func(c *celeris.Context) error {
			var v struct {
				Page int `query:"page" default:"1"`
			}
			if err := c.BindQuery(&v); err != nil {
				return err
			}
			return c.String(200, "%d", v.Page)
		})
	})
	if code, body := doReq(t, "GET", "http://"+addr+"/q?junk=%zz&page=3", "", ""); code != 400 {
		t.Errorf("status = %d %q, want 400", code, body)
	}
	if code, body := doReq(t, "GET", "http://"+addr+"/q?page=3", "", ""); code != 200 || body != "3" {
		t.Errorf("good query: %d %q", code, body)
	}
}

// BindAll routes a form body by media type: case-insensitive, parameters after
// the type allowed.
func TestBindAllFormContentTypeIsCaseInsensitiveAndTakesParameters(t *testing.T) {
	type req struct {
		ID int `form:"id" json:"id"`
	}
	for _, ct := range []string{
		"application/x-www-form-urlencoded",
		"Application/X-WWW-Form-Urlencoded",
		"application/x-www-form-urlencoded; charset=UTF-8",
		"APPLICATION/X-WWW-FORM-URLENCODED ;charset=utf-8",
	} {
		ctx, _ := celeristest.NewContextT(t, "POST", "/x",
			celeristest.WithContentType(ct), celeristest.WithBody([]byte("id=12")))
		var got req
		if err := ctx.BindAll(&got); err != nil || got.ID != 12 {
			t.Errorf("%q: ID = %d, err = %v", ct, got.ID, err)
		}
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("id", "13")
	_ = mw.Close()
	ct := strings.Replace(mw.FormDataContentType(), "multipart/form-data", "Multipart/Form-Data", 1)
	ctx, _ := celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType(ct), celeristest.WithBody(buf.Bytes()))
	var got req
	if err := ctx.BindAll(&got); err != nil || got.ID != 13 {
		t.Errorf("multipart: ID = %d, err = %v", got.ID, err)
	}
	// A JSON body with a charset is still JSON.
	ctx, _ = celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType("application/json; charset=utf-8"), celeristest.WithBody([]byte(`{"id":5}`)))
	got = req{}
	if err := ctx.BindAll(&got); err != nil || got.ID != 5 {
		t.Errorf("json: ID = %d, err = %v", got.ID, err)
	}
}

func TestBindDetectsXMLBodyCaseInsensitively(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType("Application/XML; charset=utf-8"),
		celeristest.WithBody([]byte(`<r><A>5</A></r>`)))
	var v struct {
		A int `xml:"A"`
	}
	if err := ctx.Bind(&v); err != nil || v.A != 5 {
		t.Fatalf("A = %d, err = %v", v.A, err)
	}
}

// A tag's name is the part before the first comma, as encoding/json reads it;
// options after it are ignored. The default tag is the value as written.
func TestTagOptionsAfterACommaAreIgnored(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/u/7?q=2",
		append(formOpts("f=3"), celeristest.WithParam("p", "1"), celeristest.WithHeader("X-H", "4"))...)
	var got struct {
		P int    `param:"p,omitempty"`
		Q int    `query:"q,omitempty"`
		H int    `header:"x-h,omitempty"`
		F int    `form:"f,omitempty,string"`
		D string `query:"d,omitempty" default:"a,b"`
		N int    `query:",omitempty"`
		S int    `query:"-"`
	}
	if err := ctx.BindAll(&got); err != nil {
		t.Fatal(err)
	}
	if got.P != 1 || got.Q != 2 || got.H != 4 || got.F != 3 {
		t.Errorf("got %+v, want P=1 Q=2 H=4 F=3", got)
	}
	if got.D != "a,b" {
		t.Errorf("D = %q, want the default as written", got.D)
	}
	if got.N != 0 || got.S != 0 {
		t.Errorf("a tag with no name or \"-\" bound a value: %+v", got)
	}
	var be *celeris.BindError
	ctx, _ = celeristest.NewContextT(t, "GET", "/x?q=abc")
	err := ctx.BindQuery(&got)
	if !errors.As(err, &be) || be.Key != "q" {
		t.Errorf("BindError key = %v, want the name without options (%v)", be, err)
	}
}
