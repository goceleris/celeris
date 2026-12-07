package celeris_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/url"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/celeristest"
)

// The binding rules documented on Context.Bind, one test per rule.

func formOpts(body string) []celeristest.Option {
	return []celeristest.Option{
		celeristest.WithContentType("application/x-www-form-urlencoded"),
		celeristest.WithBody([]byte(body)),
	}
}

func statusOf(err error) int {
	var he *celeris.HTTPError
	if errors.As(err, &he) {
		return he.Code
	}
	return 0
}

// --- defaults and precedence ---------------------------------------------

type idRequest struct {
	ID int `param:"id" query:"id" header:"x-id" form:"id" default:"7"`
}

func TestBindAllDefaultAppliesOnlyWhenNoSourceSuppliedTheField(t *testing.T) {
	cases := []struct {
		name   string
		target string
		opts   []celeristest.Option
		want   int
	}{
		{"param only", "/u/42", []celeristest.Option{celeristest.WithParam("id", "42")}, 42},
		{"query only", "/u?id=9", nil, 9},
		{"header only", "/u", []celeristest.Option{celeristest.WithHeader("X-Id", "11")}, 11},
		{"form only", "/u", formOpts("id=12"), 12},
		{"none", "/u", nil, 7},
		{"param with an unrelated query", "/u/42?other=1", []celeristest.Option{celeristest.WithParam("id", "42")}, 42},
		{"explicit zero", "/u?id=0", nil, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := celeristest.NewContextT(t, "GET", tc.target, tc.opts...)
			var got idRequest
			if err := ctx.BindAll(&got); err != nil {
				t.Fatalf("BindAll: %v", err)
			}
			if got.ID != tc.want {
				t.Errorf("ID = %d, want %d", got.ID, tc.want)
			}
		})
	}
}

func TestBindAllDefaultDoesNotOverwriteABodyValue(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType("application/json"),
		celeristest.WithBody([]byte(`{"ID":5}`)))
	var got struct {
		ID int `query:"id" json:"ID" default:"7"`
	}
	if err := ctx.BindAll(&got); err != nil {
		t.Fatal(err)
	}
	if got.ID != 5 {
		t.Errorf("ID = %d, want 5 from the body", got.ID)
	}
}

// Precedence when two sources supply the same field: param, then query, then
// header, then form or body; the later source wins.
func TestBindAllPrecedenceBetweenSources(t *testing.T) {
	type req struct {
		ID int `param:"id" query:"id" header:"x-id" form:"id" json:"id"`
	}
	p := celeristest.WithParam("id", "1")
	h := celeristest.WithHeader("X-Id", "3")
	jsonBody := []celeristest.Option{
		celeristest.WithContentType("application/json"),
		celeristest.WithBody([]byte(`{"id":5}`)),
	}
	cases := []struct {
		name   string
		target string
		opts   []celeristest.Option
		want   int
	}{
		{"query over param", "/u?id=2", []celeristest.Option{p}, 2},
		{"header over query", "/u?id=2", []celeristest.Option{p, h}, 3},
		{"form over header", "/u?id=2", append([]celeristest.Option{p, h}, formOpts("id=4")...), 4},
		{"json body over header", "/u?id=2", append([]celeristest.Option{p, h}, jsonBody...), 5},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := celeristest.NewContextT(t, "POST", tc.target, tc.opts...)
			var got req
			if err := ctx.BindAll(&got); err != nil {
				t.Fatal(err)
			}
			if got.ID != tc.want {
				t.Errorf("ID = %d, want %d", got.ID, tc.want)
			}
		})
	}
}

func TestBindQueryDefaultStillAppliesWhenTheSourceLacksTheKey(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/u")
	var got struct {
		Page int `query:"page" default:"1"`
	}
	if err := ctx.BindQuery(&got); err != nil || got.Page != 1 {
		t.Fatalf("Page = %d, err = %v, want 1", got.Page, err)
	}
}

// --- a form body that does not parse -------------------------------------

func TestBindFormReturnsTheParseError(t *testing.T) {
	multipartGarbage := []celeristest.Option{
		celeristest.WithContentType("multipart/form-data; boundary=b"),
		celeristest.WithBody([]byte("garbage")),
	}
	noBoundary := []celeristest.Option{
		celeristest.WithContentType("multipart/form-data"),
		celeristest.WithBody([]byte("garbage")),
	}
	cases := []struct {
		name string
		opts []celeristest.Option
	}{
		{"urlencoded", formOpts("name=%zz")},
		{"multipart garbage", multipartGarbage},
		{"multipart without a boundary", noBoundary},
	}
	type req struct {
		Name string `form:"name" default:"anon"`
	}
	binders := map[string]func(*celeris.Context, *req) error{
		"BindForm": func(c *celeris.Context, r *req) error { return c.BindForm(r) },
		"BindAll":  func(c *celeris.Context, r *req) error { return c.BindAll(r) },
	}
	for _, tc := range cases {
		for bn, bind := range binders {
			t.Run(tc.name+"/"+bn, func(t *testing.T) {
				ctx, _ := celeristest.NewContextT(t, "POST", "/x", tc.opts...)
				var got req
				err := bind(ctx, &got)
				if err == nil {
					t.Fatalf("no error for a form body that does not parse; Name = %q", got.Name)
				}
				if statusOf(err) != 400 {
					t.Errorf("status = %d, want 400 (%v)", statusOf(err), err)
				}
			})
		}
	}
}

// The first form call reports the parse error, and the next ones used to
// report success (formParsed is set before the parse). A getter that ran
// first must not hide the error from the binder.
func TestBindFormReportsTheErrorAfterAGetterRanFirst(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/x", formOpts("name=%zz")...)
	if got := ctx.FormValue("name"); got != "" {
		t.Errorf("FormValue on a bad body = %q, want the forgiving empty string", got)
	}
	if v, ok := ctx.FormValueOK("name"); ok || v != "" {
		t.Errorf("FormValueOK on a bad body = %q, %v, want empty and false", v, ok)
	}
	if got := ctx.FormValues("name"); got != nil {
		t.Errorf("FormValues on a bad body = %v, want nil", got)
	}
	var got struct {
		Name string `form:"name" default:"anon"`
	}
	if err := ctx.BindForm(&got); statusOf(err) != 400 {
		t.Fatalf("BindForm after a getter = %v, want a 400", err)
	}
	if _, err := ctx.MultipartForm(); err == nil {
		t.Error("MultipartForm after a failed parse returned no error")
	}
}

func TestBindFormGoodBodiesStillBind(t *testing.T) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("name", "ada")
	_ = mw.Close()
	ctx, _ := celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType(mw.FormDataContentType()),
		celeristest.WithBody(buf.Bytes()))
	var got struct {
		Name string `form:"name" default:"anon"`
	}
	if err := ctx.BindForm(&got); err != nil || got.Name != "ada" {
		t.Fatalf("Name = %q, err = %v", got.Name, err)
	}
}

// --- an empty value is absent for every non-string field -----------------

func TestEmptyValueIsAbsentForNonStringFields(t *testing.T) {
	type req struct {
		N   int           `query:"n" default:"3"`
		U   uint          `query:"u" default:"4"`
		F   float64       `query:"f" default:"1.5"`
		D   time.Duration `query:"d" default:"2s"`
		T   time.Time     `query:"t"`
		P   *int          `query:"p"`
		IDs []int         `query:"ids" default:"9"`
	}
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?n=&u=&f=&d=&t=&p=&ids=")
	var got req
	if err := ctx.BindQuery(&got); err != nil {
		t.Fatalf("BindQuery: %v", err)
	}
	if got.N != 3 || got.U != 4 || got.F != 1.5 || got.D != 2*time.Second {
		t.Errorf("defaults not applied: %+v", got)
	}
	if !got.T.IsZero() {
		t.Errorf("T = %v, want zero", got.T)
	}
	if got.P != nil {
		t.Errorf("P = %v, want nil", *got.P)
	}
	if len(got.IDs) != 1 || got.IDs[0] != 9 {
		t.Errorf("IDs = %v, want the default [9]", got.IDs)
	}
}

func TestEmptyValueIsAbsentInTheFormToo(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/x", formOpts("n=")...)
	var got struct {
		N int `form:"n" default:"3"`
	}
	if err := ctx.BindForm(&got); err != nil || got.N != 3 {
		t.Fatalf("N = %d, err = %v, want 3", got.N, err)
	}
}

func TestEmptyElementsOfASliceAreDropped(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?id=1&id=&id=2")
	var got struct {
		IDs []int `query:"id"`
	}
	if err := ctx.BindQuery(&got); err != nil {
		t.Fatal(err)
	}
	if len(got.IDs) != 2 || got.IDs[0] != 1 || got.IDs[1] != 2 {
		t.Errorf("IDs = %v, want [1 2]", got.IDs)
	}
}

func TestEmptyStringFieldKeepsTheEmptyString(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?s=&t=")
	var got struct {
		S  string   `query:"s" default:"d"`
		P  *string  `query:"t"`
		SS []string `query:"s"`
	}
	if err := ctx.BindQuery(&got); err != nil {
		t.Fatal(err)
	}
	if got.S != "" {
		t.Errorf("S = %q, want the empty string, not the default", got.S)
	}
	if got.P == nil || *got.P != "" {
		t.Errorf("P = %v, want a pointer to the empty string", got.P)
	}
	if len(got.SS) != 1 || got.SS[0] != "" {
		t.Errorf("SS = %q, want [\"\"]", got.SS)
	}
}

// A bool is the documented exception: a flag written without a value is true.
// url.Values makes "?flag" and "?flag=" the same, so both are true.
func TestBoolFlagWithoutAValueIsTrue(t *testing.T) {
	type req struct {
		F bool `query:"f" default:"false"`
	}
	for _, target := range []string{"/x?f", "/x?f=", "/x?f=true", "/x?f=1"} {
		ctx, _ := celeristest.NewContextT(t, "GET", target)
		var got req
		if err := ctx.BindQuery(&got); err != nil || !got.F {
			t.Errorf("%s: F = %v, err = %v, want true", target, got.F, err)
		}
	}
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?f=false")
	var got req
	if err := ctx.BindQuery(&got); err != nil || got.F {
		t.Errorf("?f=false: F = %v, err = %v", got.F, err)
	}
	ctx, _ = celeristest.NewContextT(t, "GET", "/x?f=maybe")
	if err := ctx.BindQuery(&got); err == nil || statusOf(err) != 400 {
		t.Errorf("?f=maybe: err = %v, want a 400", err)
	}
	ctx, _ = celeristest.NewContextT(t, "GET", "/x")
	got = req{}
	if err := ctx.BindQuery(&got); err != nil || got.F {
		t.Errorf("absent: F = %v, err = %v, want the default false", got.F, err)
	}
	ctx, _ = celeristest.NewContextT(t, "POST", "/x", formOpts("f=")...)
	var inForm struct {
		F bool `form:"f" default:"false"`
	}
	if err := ctx.BindForm(&inForm); err != nil || !inForm.F {
		t.Errorf("form f=: F = %v, err = %v, want true", inForm.F, err)
	}
}

func TestEmptyHeaderAndParamAreAbsent(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x",
		celeristest.WithHeader("X-N", ""), celeristest.WithHeader("X-S", ""))
	var got struct {
		N int    `header:"x-n" default:"3"`
		S string `header:"x-s" default:"d"`
	}
	if err := ctx.BindHeader(&got); err != nil {
		t.Fatal(err)
	}
	if got.N != 3 || got.S != "d" {
		t.Errorf("got %+v, want the defaults: header and param lookups cannot tell empty from absent", got)
	}
}

// --- unparsable values -----------------------------------------------------

func TestUnparsableValuesAreClientErrorsCarryingTheBindError(t *testing.T) {
	cases := []struct {
		name   string
		target string
		v      any
	}{
		{"int abc", "/x?v=abc", &struct {
			V int `query:"v"`
		}{}},
		{"int8 overflow", "/x?v=300", &struct {
			V int8 `query:"v"`
		}{}},
		{"uint negative", "/x?v=-1", &struct {
			V uint `query:"v"`
		}{}},
		{"bool maybe", "/x?v=maybe", &struct {
			V bool `query:"v"`
		}{}},
		{"float", "/x?v=1.2.3", &struct {
			V float64 `query:"v"`
		}{}},
		{"slice element", "/x?v=1&v=x", &struct {
			V []int `query:"v"`
		}{}},
		{"pointer", "/x?v=x", &struct {
			V *int `query:"v"`
		}{}},
		{"time", "/x?v=yesterday", &struct {
			V time.Time `query:"v"`
		}{}},
		{"duration", "/x?v=5", &struct {
			V time.Duration `query:"v"`
		}{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, _ := celeristest.NewContextT(t, "GET", tc.target)
			err := ctx.BindQuery(tc.v)
			var be *celeris.BindError
			if !errors.As(err, &be) {
				t.Fatalf("err = %v, want a *BindError reachable with errors.As", err)
			}
			if be.Source != "query" || be.Key != "v" || be.Err == nil {
				t.Errorf("BindError = %+v", be)
			}
			if statusOf(err) != 400 {
				t.Errorf("status = %d, want 400", statusOf(err))
			}
		})
	}
}

func TestBindErrorsOfEverySourceAre400(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/x", append(formOpts("v=x"),
		celeristest.WithParam("v", "x"), celeristest.WithHeader("X-V", "x"))...)
	var got struct {
		V int `param:"v" header:"x-v" form:"v"`
	}
	for name, bind := range map[string]func(any) error{
		"param":  ctx.BindParams,
		"header": ctx.BindHeader,
		"form":   ctx.BindForm,
		"all":    ctx.BindAll,
	} {
		err := bind(&got)
		var be *celeris.BindError
		if !errors.As(err, &be) || statusOf(err) != 400 {
			t.Errorf("%s: err = %v (status %d), want a BindError answered 400", name, err, statusOf(err))
		}
	}
}

// A bad default tag and an unsupported field type are the server's mistake,
// not the client's: they stay plain errors, answered 500.
func TestProgrammerErrorsAreNotClientErrors(t *testing.T) {
	t.Run("bad default", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "GET", "/x")
		var got struct {
			N int `query:"n" default:"abc"`
		}
		err := ctx.BindQuery(&got)
		if err == nil || statusOf(err) != 0 {
			t.Fatalf("err = %v (status %d), want a plain error", err, statusOf(err))
		}
	})
	t.Run("bad default is reported when a source supplies the field", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "GET", "/x?n=1")
		var got struct {
			N int `query:"n" default:"abc"`
		}
		if err := ctx.BindAll(&got); err == nil || statusOf(err) != 0 {
			t.Fatalf("err = %v, want a plain error", err)
		}
	})
	for name, v := range map[string]any{
		"map": &struct {
			M map[string]int `query:"v"`
		}{},
		"array": &struct {
			A [2]int `query:"v"`
		}{},
		"bytes": &struct {
			B []byte `query:"v"`
		}{},
		"struct": &struct {
			S struct{ A int } `query:"v"`
		}{},
		"complex": &struct {
			C complex128 `query:"v"`
		}{},
	} {
		t.Run("unsupported "+name, func(t *testing.T) {
			ctx, _ := celeristest.NewContextT(t, "GET", "/x?v=1")
			err := ctx.BindQuery(v)
			var be *celeris.BindError
			if !errors.As(err, &be) {
				t.Fatalf("err = %v, want a *BindError", err)
			}
			if statusOf(err) != 0 {
				t.Errorf("status = %d, want a plain error (500)", statusOf(err))
			}
		})
	}
	t.Run("non-pointer", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "GET", "/x")
		if err := ctx.BindQuery(struct{}{}); err == nil || statusOf(err) != 0 {
			t.Fatalf("err = %v, want a plain error", err)
		}
	})
}

// --- body decode errors -----------------------------------------------------

func TestBodyDecodeErrorsAre400WithTheDecoderErrorReachable(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType("application/json"), celeristest.WithBody([]byte(`{`)))
	var v struct{ A int }
	for name, bind := range map[string]func(any) error{"Bind": ctx.Bind, "BindJSON": ctx.BindJSON, "BindAll": ctx.BindAll} {
		err := bind(&v)
		var se *json.SyntaxError
		if statusOf(err) != 400 || !errors.As(err, &se) {
			t.Errorf("%s: err = %v (status %d), want a 400 reaching the *json.SyntaxError", name, err, statusOf(err))
		}
	}
	ctx, _ = celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType("application/json"), celeristest.WithBody([]byte(`{"A":"x"}`)))
	err := ctx.Bind(&v)
	var ue *json.UnmarshalTypeError
	if !errors.As(err, &ue) || statusOf(err) != 400 {
		t.Errorf("type mismatch: err = %v", err)
	}
	ctx, _ = celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType("application/xml"), celeristest.WithBody([]byte(`<a>`)))
	for name, bind := range map[string]func(any) error{"Bind": ctx.Bind, "BindXML": ctx.BindXML} {
		if err := bind(&v); statusOf(err) != 400 {
			t.Errorf("%s xml: err = %v, want a 400", name, err)
		}
	}
}

func TestBodyDecodeNonPointerStaysPlain(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/x",
		celeristest.WithContentType("application/json"), celeristest.WithBody([]byte(`{}`)))
	if err := ctx.Bind(struct{}{}); err == nil || statusOf(err) != 0 {
		t.Fatalf("err = %v, want a plain error", err)
	}
}

func TestEmptyBodyStaysTheSentinel(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/x")
	var v struct{ A int }
	if err := ctx.Bind(&v); err != celeris.ErrEmptyBody { //nolint:errorlint // identity is the documented contract
		t.Fatalf("err = %v, want the ErrEmptyBody sentinel itself", err)
	}
}

// --- embedded structs follow encoding/json ---------------------------------

type EmbPage struct {
	Page int `query:"page" json:"page" default:"1"`
}

type embPageLower struct {
	Page int `query:"page" json:"page" default:"1"`
}

type EmbQ struct {
	Q int `query:"q"`
}

type embQLower struct {
	Q int `query:"q"`
}

func TestEmbeddedStructsBindLikeEncodingJSON(t *testing.T) {
	t.Run("exported value", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "GET", "/x?page=4&x=1")
		var got struct {
			EmbPage
			X int `query:"x"`
		}
		if err := ctx.BindQuery(&got); err != nil || got.Page != 4 || got.X != 1 {
			t.Fatalf("got %+v, err = %v", got, err)
		}
	})
	t.Run("unexported value", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "GET", "/x?page=4&x=1")
		var got struct {
			embPageLower
			X int `query:"x"`
		}
		if err := ctx.BindQuery(&got); err != nil || got.Page != 4 || got.X != 1 {
			t.Fatalf("got %+v, err = %v", got, err)
		}
		var viaJSON struct {
			embPageLower
		}
		if err := json.Unmarshal([]byte(`{"page":4}`), &viaJSON); err != nil || viaJSON.Page != 4 {
			t.Fatalf("encoding/json reference: %+v, %v", viaJSON, err)
		}
	})
	t.Run("unexported value default", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "GET", "/x")
		var got struct{ embPageLower }
		if err := ctx.BindAll(&got); err != nil || got.Page != 1 {
			t.Fatalf("got %+v, err = %v", got, err)
		}
	})
	t.Run("exported pointer is allocated when a value arrives", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "GET", "/x?page=4")
		var got struct{ *EmbPage }
		if err := ctx.BindQuery(&got); err != nil || got.EmbPage == nil || got.Page != 4 {
			t.Fatalf("got %+v, err = %v", got, err)
		}
	})
	t.Run("exported pointer stays nil when nothing arrives", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "GET", "/x?other=1")
		var got struct {
			*EmbQ
			X int `query:"x"`
		}
		if err := ctx.BindQuery(&got); err != nil || got.EmbQ != nil {
			t.Fatalf("got %+v, err = %v, want the pointer left nil", got, err)
		}
	})
	t.Run("unexported pointer, nil: reported, no panic", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "GET", "/x?page=4")
		var got struct{ *embPageLower }
		err := ctx.BindQuery(&got)
		if err == nil || statusOf(err) != 0 {
			t.Fatalf("err = %v, want a plain error naming the embedded pointer (as encoding/json does)", err)
		}
		var viaJSON struct{ *embPageLower }
		if jerr := json.Unmarshal([]byte(`{"page":4}`), &viaJSON); jerr == nil {
			t.Fatal("encoding/json reference changed: it now sets an unexported embedded pointer")
		}
	})
	t.Run("unexported pointer, nil, no value: no error", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "GET", "/x?other=1")
		var got struct {
			*embQLower
			X int `query:"x"`
		}
		if err := ctx.BindQuery(&got); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("unexported pointer, preallocated: bound", func(t *testing.T) {
		ctx, _ := celeristest.NewContextT(t, "GET", "/x?page=4")
		got := struct{ *embPageLower }{&embPageLower{}}
		if err := ctx.BindQuery(&got); err != nil || got.Page != 4 {
			t.Fatalf("got %+v, err = %v", got.embPageLower, err)
		}
	})
}

// --- Bind and form bodies ----------------------------------------------------

func TestBindReadsAFormBodyAsJSON(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "POST", "/x", formOpts(url.Values{"id": {"12"}}.Encode())...)
	var v struct {
		ID int `form:"id" json:"id"`
	}
	err := ctx.Bind(&v)
	if err == nil || statusOf(err) != 400 {
		t.Fatalf("err = %v: Bind decodes every non-XML content type as JSON; a form body needs BindForm or BindAll", err)
	}
}

// A struct that embeds a pointer to its own type must not send the walk
// into a loop.
type EmbLoop struct {
	*EmbLoop
	A int `query:"a"`
}

func TestEmbeddedPointerToItselfTerminates(t *testing.T) {
	ctx, _ := celeristest.NewContextT(t, "GET", "/x?a=1")
	var got EmbLoop
	if err := ctx.BindQuery(&got); err != nil || got.A != 1 {
		t.Fatalf("got A = %d, err = %v", got.A, err)
	}
}

// A default alone never needs the embedded pointer: encoding/json reports a
// nil pointer to an unexported struct type only when a value arrives, and a
// default is no value.
func TestUnexportedEmbeddedPointerWithADefaultIsLeftNil(t *testing.T) {
	for name, bind := range map[string]func(*celeris.Context, any) error{
		"BindQuery": func(c *celeris.Context, v any) error { return c.BindQuery(v) },
		"BindAll":   func(c *celeris.Context, v any) error { return c.BindAll(v) },
	} {
		t.Run(name, func(t *testing.T) {
			ctx, _ := celeristest.NewContextT(t, "GET", "/x?x=2")
			var got struct {
				*embPageLower
				X int `query:"x"`
			}
			if err := bind(ctx, &got); err != nil {
				t.Fatalf("err = %v, want none: only a default reached the unexported pointer", err)
			}
			if got.embPageLower != nil || got.X != 2 {
				t.Errorf("got %+v, want the pointer nil and X = 2", got.X)
			}
		})
	}
}
