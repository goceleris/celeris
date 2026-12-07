package celeris_test

// Probes of the binding rules: each test states the expected behaviour.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// --- embedded structs --------------------------------------------------

type rvNode struct {
	*rvNode
	X int `query:"x" json:"X"`
}

// encoding/json binds only the shallowest X and leaves the embedded
// self-pointer nil.
func TestSelfEmbeddedPointerIsNotChained(t *testing.T) {
	var j rvNode
	_ = json.Unmarshal([]byte(`{"X":5}`), &j)
	t.Logf("encoding/json: X=%d nested=%v", j.X, j.rvNode != nil)

	ctx, _ := celeristest.NewContextT(t, "GET", "/x", celeristest.WithQuery("x", "5"))
	var n rvNode
	if err := ctx.BindQuery(&n); err != nil {
		t.Fatalf("BindQuery: %v", err)
	}
	depth := 0
	for p := n.rvNode; p != nil; p = p.rvNode {
		depth++
	}
	if n.X != 5 || depth != 0 {
		t.Errorf("X=%d, allocated a chain of %d nested *rvNode (encoding/json: X=%d, chain 0)", n.X, depth, j.X)
	}
}

type rvInner struct {
	ID int `query:"id" json:"id"`
}
type rvOuter struct {
	rvInner
	ID int `query:"id" json:"id"`
}

// Go's promotion rule (and encoding/json): the shallower ID dominates.
func TestShadowedPromotedFieldIsNotBound(t *testing.T) {
	var j rvOuter
	_ = json.Unmarshal([]byte(`{"id":5}`), &j)
	ctx, _ := celeristest.NewContextT(t, "GET", "/x", celeristest.WithQuery("id", "5"))
	var o rvOuter
	if err := ctx.BindQuery(&o); err != nil {
		t.Fatalf("BindQuery: %v", err)
	}
	if o.rvInner.ID != j.rvInner.ID {
		t.Errorf("inner shadowed ID = %d, encoding/json leaves %d", o.rvInner.ID, j.rvInner.ID)
	}
}

type rvA struct {
	*rvA     //nolint:unused // embedded for the walk
	*rvB     //nolint:unused // embedded for the walk
	*rvC     //nolint:unused // embedded for the walk
	X    int `query:"x"`
}
type rvB struct { //nolint:unused // bound by reflection
	*rvA
	*rvB
	*rvC
}
type rvC struct { //nolint:unused // bound by reflection
	*rvA
	*rvB
	*rvC
}

// A struct graph with cycles through embedded pointers: the walk is bounded by
// depth 16 only, so it is exponential in the branching factor, on every bind,
// with or without request values.
func TestEmbeddedPointerCycleCost(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x")
	var v rvA
	start := time.Now()
	done := make(chan error, 1)
	go func() { done <- ctx.BindQuery(&v) }()
	select {
	case err := <-done:
		el := time.Since(start)
		t.Logf("one BindQuery with no query on a 3-way embedded cycle: %v (err %v)", el, err)
		if el > 100*time.Millisecond {
			t.Errorf("one bind took %v", el)
		}
	case <-time.After(20 * time.Second):
		t.Errorf("one BindQuery did not finish within 20s")
	}
}

type RvL3 struct {
	Z int `query:"z"`
}
type rvl2 struct {
	*RvL3
	Y int `query:"y"`
}
type RvL1 struct {
	rvl2
	X int `query:"x"`
}

func TestEmbeddedThreeDeep(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x",
		celeristest.WithQuery("x", "1"), celeristest.WithQuery("y", "2"), celeristest.WithQuery("z", "3"))
	var v struct{ RvL1 }
	if err := ctx.BindQuery(&v); err != nil {
		t.Fatalf("BindQuery: %v", err)
	}
	if v.X != 1 || v.Y != 2 || v.RvL3 == nil || v.Z != 3 {
		t.Errorf("got X=%d Y=%d L3=%v", v.X, v.Y, v.RvL3)
	}
}

type rvHidden struct {
	H int `query:"h"`
}

func TestUnexportedEmbeddedNilPointerErrorsOnlyWithAValue(t *testing.T) {
	type S struct {
		*rvHidden
		A int `query:"a"`
	}
	ctx, _ := celeristest.NewContextT(t, "GET", "/x", celeristest.WithQuery("a", "1"))
	var s S
	if err := ctx.BindQuery(&s); err != nil {
		t.Errorf("no value for the hidden field: err %v", err)
	}
	ctx2, _ := celeristest.NewContextT(t, "GET", "/x", celeristest.WithQuery("h", "1"))
	var s2 S
	err := ctx2.BindQuery(&s2)
	if err == nil || statusOf(err) != 0 {
		t.Errorf("value for the hidden field: err %v status %d, want a plain error", err, statusOf(err))
	}
}

// --- empty values, duplicates, pointers, slices, time ------------------

// A duplicate key: a string or bool field binds the first value, even an empty
// one; any other scalar binds the first non-empty value.
func TestDuplicateKeyFirstValueRules(t *testing.T) {
	addr := startStd(t, celeris.Config{}, func(s *celeris.Server) {
		s.GET("/q", func(c *celeris.Context) error {
			var v struct {
				Name string `query:"name"`
				F    bool   `query:"f"`
				N    int    `query:"n"`
			}
			if err := c.BindQuery(&v); err != nil {
				return err
			}
			return c.String(200, "%q %v %d", v.Name, v.F, v.N)
		})
	})
	_, body := doReq(t, "GET", "http://"+addr+"/q?name=&name=bob&f=&f=false&n=&n=4", "", "")
	if body != `"" true 4` {
		t.Errorf("got %s, want \"\" true 4", body)
	}
}

func TestPointersSlicesTimeDefaults(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x",
		celeristest.WithQuery("t", ""), celeristest.WithQuery("p", ""),
		celeristest.WithQuery("s", ""), celeristest.WithQuery("s", "2"))
	var v struct {
		T  time.Time `query:"t"`
		P  *int      `query:"p"`
		PD *int      `query:"pd" default:"5"`
		S  []int     `query:"s"`
		SD []int     `query:"sd" default:"1"`
		SS []string  `query:"s"`
	}
	if err := ctx.BindQuery(&v); err != nil {
		t.Fatalf("BindQuery: %v", err)
	}
	if !v.T.IsZero() || v.P != nil || v.PD == nil || *v.PD != 5 || len(v.S) != 1 || v.S[0] != 2 ||
		len(v.SD) != 1 || v.SD[0] != 1 || len(v.SS) != 2 {
		t.Errorf("got %+v", v)
	}
	ctx2, _ := celeristest.NewContextT(t, "GET", "/x", celeristest.WithQuery("t", "bad"))
	var w struct {
		T time.Time `query:"t"`
	}
	if err := ctx2.BindQuery(&w); statusOf(err) != 400 {
		t.Errorf("bad time: %v", err)
	}
	ctx3, _ := celeristest.NewContextT(t, "GET", "/x")
	var bd struct {
		S []int `query:"s" default:"1,2"`
	}
	err := ctx3.BindQuery(&bd)
	var be *celeris.BindError
	if err == nil || statusOf(err) != 0 || !errors.As(err, &be) {
		t.Errorf("slice default 1,2: %v, want a plain BindError", err)
	}
}

func TestBoolForms(t *testing.T) {
	addr := startStd(t, celeris.Config{}, func(s *celeris.Server) {
		s.POST("/f", func(c *celeris.Context) error {
			var v struct {
				Q  bool   `query:"q"`
				F  bool   `form:"f"`
				P  *bool  `query:"p"`
				SL []bool `query:"sl"`
			}
			if err := c.BindAll(&v); err != nil {
				return err
			}
			return c.String(200, "%v %v %v %v", v.Q, v.F, v.P != nil && *v.P, v.SL)
		})
	})
	code, body := doReq(t, "POST", "http://"+addr+"/f?q&p=&sl=&sl=false", "application/x-www-form-urlencoded", "f=")
	if code != 200 || body != "true true true [true false]" {
		t.Errorf("%d %s", code, body)
	}
}

func TestRepeatedFormKeys(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/x", formOpts("a=1&a=2&b=&b=3&c=x&c=")...)
	var v struct {
		A  int    `form:"a"`
		AS []int  `form:"a"`
		B  int    `form:"b"`
		C  string `form:"c"`
	}
	if err := ctx.BindForm(&v); err != nil {
		t.Fatal(err)
	}
	if v.A != 1 || len(v.AS) != 2 || v.B != 3 || v.C != "x" {
		t.Errorf("%+v", v)
	}
}

// --- multipart -----------------------------------------------------------

func TestMultipartBinding(t *testing.T) {
	addr := startStd(t, celeris.Config{MaxFormSize: 1024, MaxRequestBodySize: 1 << 20}, func(s *celeris.Server) {
		s.POST("/m", func(c *celeris.Context) error {
			var v struct {
				Name string `form:"name"`
				File string `form:"file"`
				N    int    `form:"n" default:"9"`
			}
			if err := c.BindAll(&v); err != nil {
				return err
			}
			return c.String(200, "%s|%s|%d", v.Name, v.File, v.N)
		})
	})
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("name", "ann")
	_ = mw.WriteField("n", "")
	fw, _ := mw.CreateFormFile("file", "a.txt")
	_, _ = fw.Write([]byte("filedata"))
	_ = mw.Close()
	code, body := doReq(t, "POST", "http://"+addr+"/m", mw.FormDataContentType(), buf.String())
	if code != 200 || body != "ann||9" {
		t.Errorf("good multipart: %d %s", code, body)
	}
	// Broken boundary.
	code, body = doReq(t, "POST", "http://"+addr+"/m", "multipart/form-data; boundary=zzz", buf.String())
	if code != 400 {
		t.Errorf("wrong boundary: %d %s", code, body)
	}
	// Missing boundary.
	code, _ = doReq(t, "POST", "http://"+addr+"/m", "multipart/form-data", buf.String())
	if code != 400 {
		t.Errorf("missing boundary: %d", code)
	}
	// A non-file part over MaxFormSize.
	var big bytes.Buffer
	mw2 := multipart.NewWriter(&big)
	_ = mw2.WriteField("name", strings.Repeat("x", 4096))
	_ = mw2.Close()
	code, body = doReq(t, "POST", "http://"+addr+"/m", mw2.FormDataContentType(), big.String())
	// Go's multipart reader reserves 10 MB beyond MaxFormSize for non-file
	// parts, so a part this size is bound.
	if code != 200 {
		t.Errorf("part over MaxFormSize: %d %q", code, body)
	}
}

// --- 413 through every variant ---------------------------------------------

func Test413ThroughEveryBinder(t *testing.T) {
	type V struct {
		A string `json:"A" xml:"A" form:"a" query:"q"`
	}
	addr := startStd(t, celeris.Config{MaxRequestBodySize: 64}, func(s *celeris.Server) {
		s.POST("/bind", func(c *celeris.Context) error { var v V; return c.Bind(&v) })
		s.POST("/json", func(c *celeris.Context) error { var v V; return c.BindJSON(&v) })
		s.POST("/xml", func(c *celeris.Context) error { var v V; return c.BindXML(&v) })
		s.POST("/form", func(c *celeris.Context) error { var v V; return c.BindForm(&v) })
		s.POST("/all", func(c *celeris.Context) error { var v V; return c.BindAll(&v) })
	})
	big := strings.Repeat("x", 500)
	for _, tc := range []struct{ path, ct, body string }{
		{"/bind", "application/json", `{"A":"` + big + `"}`},
		{"/json", "application/json", `{"A":"` + big + `"}`},
		{"/xml", "application/xml", `<V><A>` + big + `</A></V>`},
		{"/form", "application/x-www-form-urlencoded", "a=" + big},
		{"/form", "multipart/form-data; boundary=b", "--b\r\nContent-Disposition: form-data; name=\"a\"\r\n\r\n" + big + "\r\n--b--\r\n"},
		{"/all", "application/x-www-form-urlencoded", "a=" + big},
		{"/all", "application/json", `{"A":"` + big + `"}`},
	} {
		if code, _ := doReq(t, "POST", "http://"+addr+tc.path, tc.ct, tc.body); code != 413 {
			t.Errorf("%s %s: %d, want 413", tc.path, tc.ct, code)
		}
	}
}

// --- content types, GET with a body, param vs body ----------------------------

func TestBindContentTypeMatrix(t *testing.T) {
	type V struct {
		A string `json:"a" xml:"a" form:"a"`
	}
	run := func(ct, body string, all bool) (string, error) {
		ctx, _ := celeristest.NewContextT(t, "POST", "/x", celeristest.WithContentType(ct), celeristest.WithBody([]byte(body)))
		var v V
		var err error
		if all {
			err = ctx.BindAll(&v)
		} else {
			err = ctx.Bind(&v)
		}
		return v.A, err
	}
	if a, err := run("Application/X-WWW-Form-Urlencoded; Charset=UTF-8", "a=1", true); a != "1" || err != nil {
		t.Errorf("BindAll mixed-case form: %q %v", a, err)
	}
	if a, err := run("TEXT/XML; charset=utf-8", "<V><a>2</a></V>", false); a != "2" || err != nil {
		t.Errorf("Bind upper-case XML: %q %v", a, err)
	}
	if a, err := run(" application/xml ;charset=x", "<V><a>3</a></V>", false); a != "3" || err != nil {
		t.Errorf("Bind spaced XML: %q %v", a, err)
	}
	a, err := run("application/xml-dtd", "<V><a>4</a></V>", false)
	t.Logf("application/xml-dtd now: %q status %d (%v)", a, statusOf(err), err)
	a, err = run("application/problem+xml", "<V><a>5</a></V>", false)
	t.Logf("application/problem+xml: %q status %d", a, statusOf(err))
	// A malformed parameter list still routes to the form binder in BindAll.
	a, err = run("application/x-www-form-urlencoded; charset", "a=6", true)
	t.Logf("form with a bad parameter: %q %v", a, err)
	if a != "6" && err == nil {
		t.Errorf("BindAll took the form route for a bad-parameter form content type and bound nothing, with no error")
	}
}

func TestJSONBodyCanOverwriteAParamField(t *testing.T) {
	addr := startStd(t, celeris.Config{}, func(s *celeris.Server) {
		h := func(c *celeris.Context) error {
			var v struct {
				ID int `param:"id" json:"id"`
			}
			if err := c.BindAll(&v); err != nil {
				return err
			}
			return c.String(200, "%d", v.ID)
		}
		s.POST("/u/:id", h)
		s.GET("/u/:id", h)
	})
	for _, tc := range []struct {
		m, body string
		code    int
		want    string
	}{
		{"POST", `{"id":5}`, 200, "5"},
		{"POST", `{"x":1}`, 200, "42"},
		{"POST", `{"id":"abc"}`, 400, ""},
		{"GET", `{"id":6}`, 200, "6"},
	} {
		code, body := doReq(t, tc.m, "http://"+addr+"/u/42", "application/json", tc.body)
		if code != tc.code || (tc.want != "" && body != tc.want) {
			t.Errorf("%s %s: %d %q", tc.m, tc.body, code, body)
		}
	}
}

// --- malformed query string -----------------------------------------------

func TestMalformedQueryAfterGetters(t *testing.T) {
	addr := startStd(t, celeris.Config{}, func(s *celeris.Server) {
		s.GET("/q", func(c *celeris.Context) error {
			var v struct {
				ID int `query:"id" default:"3"`
			}
			if c.Query("pre") == "values" {
				_ = c.QueryValues("id")
			} else if c.Query("pre") == "single" {
				_ = c.Query("id")
			}
			if err := c.BindQuery(&v); err != nil {
				return err
			}
			return c.String(200, "%d %q", v.ID, c.Query("id"))
		})
		s.POST("/nq", func(c *celeris.Context) error {
			var v struct {
				A int `json:"a"`
			}
			if err := c.BindAll(&v); err != nil {
				return err
			}
			return c.String(200, "%d", v.A)
		})
	})
	for _, q := range []string{"id=%zz", "id=1;a=2", "pre=values&id=%zz", "pre=single&x=%zz"} {
		code, body := doReq(t, "GET", "http://"+addr+"/q?"+q, "", "")
		if code != 400 {
			t.Errorf("?%s: %d %q", q, code, body)
		}
		if strings.Contains(body, "zz") || strings.Contains(body, ";") {
			t.Errorf("?%s: 400 body echoes the request: %q", q, body)
		}
	}
	code, body := doReq(t, "POST", "http://"+addr+"/nq?utm=%zz", "application/json", `{"a":1}`)
	t.Logf("BindAll on a struct with no query tags, junk query: %d %q", code, body)
}

// --- error answers: server path and ToHandler ---------------------------------

func TestErrorShapesAnsweredByServerAndToHandler(t *testing.T) {
	bindErr := func(c *celeris.Context) error {
		var v struct {
			N int `query:"n"`
		}
		return c.BindQuery(&v)
	}
	handlers := map[string]celeris.HandlerFunc{
		"bind":      bindErr,
		"wrapped":   func(c *celeris.Context) error { return fmt.Errorf("ctx: %w", bindErr(c)) },
		"empty":     func(c *celeris.Context) error { var v struct{ A int }; return c.Bind(&v) },
		"emptywrap": func(c *celeris.Context) error { return fmt.Errorf("x: %w", celeris.ErrEmptyBody) },
		"canceled":  func(c *celeris.Context) error { return context.Canceled },
		"abort":     func(c *celeris.Context) error { return http.ErrAbortHandler },
		"teapot":    func(c *celeris.Context) error { return celeris.NewHTTPError(418, "tea") },
		"hdr":       func(c *celeris.Context) error { c.SetHeader("x-a", "1"); return celeris.NewHTTPError(409, "c") },
		"zero":      func(c *celeris.Context) error { return celeris.NewHTTPError(0, "zero") },
		"joined":    func(c *celeris.Context) error { return errors.Join(errors.New("a"), celeris.ErrEmptyBody) },
	}
	want := map[string]int{"bind": 400, "wrapped": 400, "empty": 400, "emptywrap": 400, "canceled": 500,
		"abort": 500, "teapot": 418, "hdr": 409, "joined": 400}

	addr := startStd(t, celeris.Config{}, func(s *celeris.Server) {
		for name, h := range handlers {
			s.GET("/"+name, h)
		}
	})
	for name, h := range handlers {
		srvRes, err := http.Get("http://" + addr + "/" + name + "?n=x")
		if err != nil {
			t.Logf("server %s: transport error %v", name, err)
			continue
		}
		sb, _ := io.ReadAll(srvRes.Body)
		_ = srvRes.Body.Close()

		rec := httptest.NewRecorder()
		celeris.ToHandler(h).ServeHTTP(rec, httptest.NewRequest("GET", "/"+name+"?n=x", nil))
		t.Logf("%-10s server %d %q x-a=%q | ToHandler %d %q x-a=%q", name, srvRes.StatusCode, sb, srvRes.Header.Get("x-a"),
			rec.Code, strings.TrimSpace(rec.Body.String()), rec.Header().Get("x-a"))
		if w, ok := want[name]; ok {
			if srvRes.StatusCode != w {
				t.Errorf("server %s: %d want %d", name, srvRes.StatusCode, w)
			}
			if rec.Code != w {
				t.Errorf("ToHandler %s: %d want %d", name, rec.Code, w)
			}
		}
		if srvRes.StatusCode != rec.Code {
			t.Errorf("%s: server %d vs ToHandler %d", name, srvRes.StatusCode, rec.Code)
		}
	}
}

// A custom error handler still gets the error the handler returned, untouched.
func TestCustomErrorHandlerStillSeesTheOriginalError(t *testing.T) {
	got := make(chan error, 4)
	addr := startStd(t, celeris.Config{}, func(s *celeris.Server) {
		s.OnError(func(c *celeris.Context, err error) {
			got <- err
			_ = c.String(299, "custom")
		})
		s.GET("/e", func(c *celeris.Context) error { return celeris.ErrEmptyBody })
		s.GET("/p", func(c *celeris.Context) error { return errors.New("plain") })
	})
	code, body := doReq(t, "GET", "http://"+addr+"/e", "", "")
	if e := <-got; e != celeris.ErrEmptyBody || code != 299 || body != "custom" { //nolint:errorlint // the sentinel is returned as itself
		t.Errorf("custom handler: %v %d %q", e, code, body)
	}
	code, _ = doReq(t, "GET", "http://"+addr+"/p", "", "")
	if e := <-got; e == nil || code != 299 {
		t.Errorf("custom handler plain: %v %d", e, code)
	}
}

// --- tag options --------------------------------------------------------------

func TestTagOptionsOfEverySource(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x",
		celeristest.WithQuery("id", "x"), celeristest.WithQuery("", "1"), celeristest.WithHeader("x-n", "4"))
	var v struct {
		ID int    `query:"id,omitempty"`
		E  int    `query:",omitempty"`
		H  int    `header:"X-N,opt"`
		D  string `query:"d" default:"a,b"`
	}
	err := ctx.BindAll(&v)
	var be *celeris.BindError
	if !errors.As(err, &be) || be.Key != "id" || statusOf(err) != 400 {
		t.Fatalf("err %v key %v", err, be)
	}
	ctx2, _ := celeristest.NewContextT(t, "GET", "/x", celeristest.WithQuery("", "1"), celeristest.WithHeader("x-n", "4"))
	var w struct {
		E int    `query:",omitempty"`
		H int    `header:"X-N,opt"`
		D string `query:"d" default:"a,b"`
	}
	if err := ctx2.BindAll(&w); err != nil || w.E != 0 || w.H != 4 || w.D != "a,b" {
		t.Errorf("%v %+v", err, w)
	}
}
