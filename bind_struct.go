package celeris

import (
	"encoding"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Struct binding: fill a typed struct from the request's path params, query
// string, headers, form values and body in one call. The rules are written
// once, on [Context.Bind].

// Validator validates a value that has just been bound, typically a struct
// with `validate:"..."` tags.
//
// celeris deliberately ships no validator implementation: the root module has
// no third-party dependencies and that is worth keeping. Plug one in — for
// example a thin wrapper over go-playground/validator — with [SetValidator]:
//
//	type pgv struct{ v *validator.Validate }
//	func (p pgv) Validate(x any) error { return p.v.Struct(x) }
//
//	celeris.SetValidator(pgv{v: validator.New()})
//
// Implementations must be safe for concurrent use: one Validator serves every
// request.
type Validator interface {
	Validate(any) error
}

// validatorHolder boxes the interface so it can live in an atomic.Pointer
// (an interface value is two words and cannot be stored atomically directly).
type validatorHolder struct{ v Validator }

var activeValidator atomic.Pointer[validatorHolder]

// SetValidator installs the process-wide [Validator] used by
// [Context.Validate]. Passing nil clears it.
//
// Process-wide rather than per-Server because Context carries no server
// backref, and adding one would grow every pooled Context on the hot path for
// a feature used by a minority of handlers. This mirrors gin's package-level
// binding.Validator. Call it once during start-up, before serving.
func SetValidator(v Validator) {
	if v == nil {
		activeValidator.Store(nil)
		return
	}
	activeValidator.Store(&validatorHolder{v: v})
}

// ErrNoValidator is returned by [Context.Validate] when no [Validator] has
// been installed with [SetValidator].
var ErrNoValidator = errors.New("celeris: no Validator installed (see celeris.SetValidator)")

// Validate runs the installed [Validator] against v.
//
// Returns [ErrNoValidator] if none is installed — silently succeeding would
// let a missing SetValidator call ship as "validation passes".
func (c *Context) Validate(v any) error {
	if keptContextCheck {
		c.panicIfKept("Validate")
	}
	h := activeValidator.Load()
	if h == nil || h.v == nil {
		return ErrNoValidator
	}
	return h.v.Validate(v)
}

// BindError reports a field that could not be bound. It carries the source,
// the wire name and the offending value so a handler can return a useful 400
// instead of a bare "invalid request".
//
// The binders return a conversion failure as an [HTTPError] with status 400
// that wraps the BindError: find it with errors.As. An unsupported field type
// and an invalid `default` tag are mistakes in the server's code, not in the
// request: they come back as a bare BindError and are answered 500.
type BindError struct {
	// Field is the Go struct field name.
	Field string
	// Source is "param", "query", "header" or "form".
	Source string
	// Key is the wire name from the tag.
	Key string
	// Value is a copy of the raw string that failed to convert (a slice
	// field's values joined with ","). It stays valid after the handler
	// returns, so an error that outlives the request (a singleflight waiter
	// or a cache follower reaching it with errors.As, an asynchronous error
	// reporter) still reads this request's value (celeris#732).
	Value string
	// Err is the underlying conversion error.
	Err error
}

func (e *BindError) Error() string {
	return fmt.Sprintf("celeris: binding %s %q into field %s: %v", e.Source, e.Key, e.Field, e.Err)
}

func (e *BindError) Unwrap() error { return e.Err }

// unsupportedFieldError is the conversion error of a field type the binders
// cannot fill. It is the server's mistake, so it is not answered 400.
type unsupportedFieldError struct{ typ reflect.Type }

func (e *unsupportedFieldError) Error() string { return "unsupported field type " + e.typ.String() }

// BindQuery fills v from the query string using `query:"name"` tags, by the
// rules on [Context.Bind]. A string field is set to the request string
// itself, valid until the handler returns (see the package doc); copy it
// before anything keeps it.
//
// A query string that does not decode (a bad %-escape, a ';') is an error: an
// [HTTPError] with status 400. [Context.Query] and [Context.QueryValues] stay
// lenient and drop such a pair.
//
// A `default` tag applies when the query lacks the key. Called after another
// single-source binder on the same struct, it would replace the value that
// binder set: use [Context.BindAll] to combine sources.
func (c *Context) BindQuery(v any) error {
	if keptContextCheck {
		c.panicIfKept("BindQuery")
	}
	rv, err := bindTarget(v, "BindQuery")
	if err != nil {
		return err
	}
	if err := c.queryError(); err != nil {
		return err
	}
	return bindStruct(rv, "query", c.queryLookup, modeSource)
}

// queryError is the 400 for a query string with a pair that does not decode: a
// binder reading it would otherwise bind what is left and apply the defaults
// for the dropped pair. The getters ([Context.Query], [Context.QueryValues])
// stay lenient.
func (c *Context) queryError() error {
	if c.rawQuery == "" {
		return nil
	}
	if !c.queryCached {
		c.parseQuery()
	}
	if c.queryErr == nil {
		return nil
	}
	return NewHTTPError(400, "celeris: invalid query string").WithError(c.queryErr)
}

// BindParams fills v from the route's path parameters using `param:"name"`
// tags, by the rules on [Context.Bind]. A string field is set to the request
// string itself, valid until the handler returns (see the package doc); copy
// it before anything keeps it.
func (c *Context) BindParams(v any) error {
	if keptContextCheck {
		c.panicIfKept("BindParams")
	}
	rv, err := bindTarget(v, "BindParams")
	if err != nil {
		return err
	}
	return bindStruct(rv, "param", c.paramLookup, modeSource)
}

// BindHeader fills v from the request headers using `header:"Name"` tags, by
// the rules on [Context.Bind]. Header lookup is case-insensitive, as elsewhere
// in celeris. A string field is set to the request string itself, valid until
// the handler returns (see the package doc); copy it before anything keeps it.
func (c *Context) BindHeader(v any) error {
	if keptContextCheck {
		c.panicIfKept("BindHeader")
	}
	rv, err := bindTarget(v, "BindHeader")
	if err != nil {
		return err
	}
	return bindStruct(rv, "header", c.headerLookup, modeSource)
}

// BindForm fills v from the request's form values using `form:"name"` tags,
// by the rules on [Context.Bind]. Parses the body as a form if it has not
// been parsed already, so it is only meaningful for form content types
// (application/x-www-form-urlencoded and multipart/form-data): for any other
// content type there are no form values and the fields keep their defaults.
//
// A form body that does not parse is an error: an [HTTPError] with status 400
// wrapping the parse error, whether or not [Context.FormValue] or another
// getter read the form first. The getters ([Context.FormValue],
// [Context.FormValueOK], [Context.FormValues]) stay forgiving: on such a body
// they report no value. A string field is set to the request string itself,
// valid until the handler returns (see the package doc); copy it before
// anything keeps it.
func (c *Context) BindForm(v any) error {
	if keptContextCheck {
		c.panicIfKept("BindForm")
	}
	rv, err := bindTarget(v, "BindForm")
	if err != nil {
		return err
	}
	return c.bindForm(rv, modeSource)
}

func (c *Context) bindForm(rv reflect.Value, mode defaultMode) error {
	if err := c.parseForm(); err != nil {
		return err
	}
	return bindStruct(rv, "form", c.formLookup, mode)
}

// BindAll fills v from every source: path params, query string, headers, form
// values, and finally the body when the request has one. The rules are on
// [Context.Bind].
//
// When two sources supply the same field, the later one wins, in the order
// path param, query, header, form or body: `GET /u/42?id=9` binds 9 into a
// field tagged both param:"id" and query:"id". The body runs last so an
// explicit JSON payload wins. A `default` tag applies only when no source
// supplied the field. A form body that does not parse is an error, as for
// [Context.BindForm].
//
// A body that is absent or empty is not an error here (unlike [Context.Bind]),
// because BindAll is routinely used on GETs that carry only query params.
//
// A string field set from a param, the query, a header or the form is the
// request string itself, valid until the handler returns (see the package
// doc); copy it before anything keeps it.
func (c *Context) BindAll(v any) error {
	if keptContextCheck {
		c.panicIfKept("BindAll")
	}
	rv, err := bindTarget(v, "BindAll")
	if err != nil {
		return err
	}
	p := planFor(rv.Type())
	// Defaults go in first and the sources overwrite them, so a default
	// applies exactly when no source supplied the field. (Each source applying
	// the default for its own missing key would overwrite what an earlier
	// source set.)
	if err := applyDefaults(rv, p); err != nil {
		return err
	}
	if err := bindStruct(rv, "param", c.paramLookup, modeNoDefault); err != nil {
		return err
	}
	// A malformed source is reported only when the struct binds from it: junk in
	// a query string the struct never reads (a tracking parameter) does not fail
	// the request.
	if p.hasKey[sourceIndex("query")] {
		if err := c.queryError(); err != nil {
			return err
		}
	}
	if err := bindStruct(rv, "query", c.queryLookup, modeNoDefault); err != nil {
		return err
	}
	if err := bindStruct(rv, "header", c.headerLookup, modeNoDefault); err != nil {
		return err
	}

	switch {
	case isFormType(mediaType(c.Header("content-type"))):
		if !p.hasKey[sourceIndex("form")] {
			return nil
		}
		if err := c.bindForm(rv, modeNoDefault); err != nil {
			return err
		}
	case len(c.Body()) > 0 && p.hasBody:
		// Body-shaped payload (JSON/XML): reuse the existing content-type
		// dispatch rather than duplicating it.
		if err := c.Bind(v); err != nil && !errors.Is(err, ErrEmptyBody) {
			return err
		}
	}
	return nil
}

// isFormType reports whether a media type is one a form body is sent as.
func isFormType(mt string) bool {
	return mt == "application/x-www-form-urlencoded" || mt == "multipart/form-data"
}

// BindAndValidate is the common path: fill v from every source, then run the
// installed [Validator].
func (c *Context) BindAndValidate(v any) error {
	if keptContextCheck {
		c.panicIfKept("BindAndValidate")
	}
	if err := c.BindAll(v); err != nil {
		return err
	}
	return c.Validate(v)
}

// lookupFunc reports the values for a wire key and whether it was present.
type lookupFunc func(key string) ([]string, bool)

func (c *Context) queryLookup(key string) ([]string, bool) {
	vals := c.QueryValues(key)
	return vals, len(vals) > 0
}

func (c *Context) formLookup(key string) ([]string, bool) {
	vals := c.FormValues(key)
	return vals, len(vals) > 0
}

// paramLookup and headerLookup cannot tell an empty value from an absent one:
// both count as absent.
func (c *Context) paramLookup(key string) ([]string, bool) {
	s := c.Param(key)
	if s == "" {
		return nil, false
	}
	return []string{s}, true
}

func (c *Context) headerLookup(key string) ([]string, bool) {
	s := c.Header(key)
	if s == "" {
		return nil, false
	}
	return []string{s}, true
}

// defaultMode says what a source binder does with a field whose key it did
// not find.
type defaultMode uint8

const (
	// modeSource applies the field's `default` tag: the binder is the only
	// source.
	modeSource defaultMode = iota
	// modeNoDefault leaves the field: BindAll has applied the defaults before
	// the sources, and a later source must not overwrite an earlier one's
	// value with a default.
	modeNoDefault
)

// bindTarget checks that v is a non-nil pointer to a struct.
func bindTarget(v any, fn string) (reflect.Value, error) {
	rv := reflect.ValueOf(v)
	if rv.Kind() != reflect.Pointer || rv.IsNil() {
		return reflect.Value{}, fmt.Errorf("celeris: %s requires a non-nil pointer to a struct, got %T", fn, v)
	}
	rv = rv.Elem()
	if rv.Kind() != reflect.Struct {
		return reflect.Value{}, fmt.Errorf("celeris: %s requires a pointer to a struct, got pointer to %s", fn, rv.Kind())
	}
	return rv, nil
}

// tagKey returns the wire name of a source tag: the part before the first
// comma, as encoding/json reads a tag, so `query:"id,omitempty"` binds "id".
// Options after the comma are ignored. An empty name, or "-", means the field is
// not bound by that source. The `default` tag is not split: it is the value as
// written.
func tagKey(tag reflect.StructTag, name string) (string, bool) {
	v, ok := tag.Lookup(name)
	if !ok {
		return "", false
	}
	key, _, _ := strings.Cut(v, ",")
	if key == "" || key == "-" {
		return "", false
	}
	return key, true
}

// sourceTags are the tags the binders read, in the order BindAll applies them.
var sourceTags = [...]string{"param", "query", "header", "form"}

// sourceSet is a set of the sources in sourceTags: bit i is sourceTags[i].
type sourceSet uint8

const everySource sourceSet = 1<<len(sourceTags) - 1

func (s sourceSet) has(i int) bool { return s&(1<<i) != 0 }

// excludedSources returns the sources a tag excludes with the name "-". It is
// asked about an embedded struct, where "-" leaves out every field behind it;
// tagKey, which reads a field's own tag, cannot tell "-" from no tag at all,
// and an embedded struct with no tag is bound.
func excludedSources(tag reflect.StructTag) sourceSet {
	var out sourceSet
	for i, name := range sourceTags {
		if key, _, _ := strings.Cut(tag.Get(name), ","); key == "-" {
			out |= 1 << i
		}
	}
	return out
}

func sourceIndex(tagName string) int {
	for i, t := range sourceTags {
		if t == tagName {
			return i
		}
	}
	return -1
}

// fieldPlan is one bindable field of a struct type, with the path to it
// through embedded structs and the wire key it has for each source.
type fieldPlan struct {
	index  []int
	name   string
	typ    reflect.Type
	keys   [len(sourceTags)]string // "" when the source does not bind the field
	def    string
	hasDef bool
}

// structPlan is the list of fields of a struct type that the binders fill.
type structPlan struct {
	fields []fieldPlan
	// hasKey[i] is whether any field has a key for sourceTags[i]; a binder for
	// a source no field uses has nothing to do.
	hasKey [len(sourceTags)]bool
	// hasBody is whether the JSON or XML decoder can set something: some exported
	// field is not excluded from both with `json:"-"` and `xml:"-"`, or the type
	// decodes itself (an Unmarshaler).
	hasBody bool
}

// plans caches the structPlan of every struct type bound so far, so the
// per-request work is a lookup and a walk over the fields: the type is
// examined once.
var plans sync.Map // reflect.Type -> *structPlan

func planFor(t reflect.Type) *structPlan {
	if p, ok := plans.Load(t); ok {
		return p.(*structPlan)
	}
	p, _ := plans.LoadOrStore(t, buildPlan(t))
	return p.(*structPlan)
}

// buildPlan finds the fields of t the way encoding/json does. It explores the
// embedded structs breadth first and a type is explored once, at the shallowest
// depth it is reached, so a pointer cycle (a struct that embeds a pointer to
// itself, or two that embed each other) ends and a type reached by two
// paths at one depth is bound through the first. The promoted fields of an
// unexported embedded struct are included (only exported fields are bound).
// An embedded struct tagged "-" for a source gives that source nothing, from
// any depth behind it (celeris#1683). "Explored once" is therefore per source:
// a type reached first through such a tag is explored again, for the sources
// the first path left out, when another path reaches it.
// Where a wire key is given by fields at different depths, the shallowest wins
// and the deeper ones are hidden for that source, as in Go's promotion rules and
// in encoding/json. Unlike encoding/json, fields at the same depth with the same
// key all bind, nothing is dropped as ambiguous (a type reached by two embedding
// paths at one depth is bound through the first path only).
func buildPlan(t reflect.Type) *structPlan {
	type leaf struct {
		index []int
		sf    reflect.StructField
		depth int
		from  sourceSet // the sources that reach the field by this path
	}
	type embedded struct {
		index []int
		typ   reflect.Type
		from  sourceSet
	}
	var leaves []leaf
	// visited holds, for each type explored, the sources it has been
	// explored for.
	visited := map[reflect.Type]sourceSet{}
	current := []embedded{{nil, t, everySource}}
	for depth := 0; len(current) > 0; depth++ {
		var next []embedded
		for _, e := range current {
			done, explored := visited[e.typ]
			from := e.from &^ done
			// A type that no source reaches is still explored once: its
			// fields count for the body decoders (hasBody).
			if explored && from == 0 {
				continue
			}
			visited[e.typ] = done | from
			for i := range e.typ.NumField() {
				sf := e.typ.Field(i)
				index := append(append(make([]int, 0, len(e.index)+1), e.index...), i)
				if sf.Anonymous {
					ft := sf.Type
					if ft.Kind() == reflect.Pointer {
						ft = ft.Elem()
					}
					if ft.Kind() == reflect.Struct {
						next = append(next, embedded{index, ft, from &^ excludedSources(sf.Tag)})
						continue
					}
				}
				if !sf.IsExported() {
					continue
				}
				leaves = append(leaves, leaf{index, sf, depth, from})
			}
		}
		current = next
	}

	// The shallowest depth that gives each key, per source.
	minDepth := [len(sourceTags)]map[string]int{}
	for i := range minDepth {
		minDepth[i] = map[string]int{}
	}
	for _, l := range leaves {
		for i, tag := range sourceTags {
			if key, ok := tagKey(l.sf.Tag, tag); ok && l.from.has(i) {
				if d, seen := minDepth[i][key]; !seen || l.depth < d {
					minDepth[i][key] = l.depth
				}
			}
		}
	}
	p := &structPlan{hasBody: decodesItself(t)}
	for _, l := range leaves {
		if l.sf.Tag.Get("json") != "-" || l.sf.Tag.Get("xml") != "-" {
			p.hasBody = true
		}
		fp := fieldPlan{index: l.index, name: l.sf.Name, typ: l.sf.Type}
		bound := false
		for i, tag := range sourceTags {
			if key, ok := tagKey(l.sf.Tag, tag); ok && l.from.has(i) && minDepth[i][key] == l.depth {
				fp.keys[i] = key
				p.hasKey[i] = true
				bound = true
			}
		}
		if !bound {
			continue
		}
		fp.def, fp.hasDef = l.sf.Tag.Lookup("default")
		p.fields = append(p.fields, fp)
	}
	return p
}

var (
	jsonUnmarshalerType = reflect.TypeFor[json.Unmarshaler]()
	xmlUnmarshalerType  = reflect.TypeFor[xml.Unmarshaler]()
	textUnmarshalerType = reflect.TypeFor[encoding.TextUnmarshaler]()
)

// decodesItself reports whether the body decoders hand the body to t: a type
// whose pointer implements json.Unmarshaler, xml.Unmarshaler or
// encoding.TextUnmarshaler, itself or by promotion from an embedded struct,
// reads the body whatever its fields are.
func decodesItself(t reflect.Type) bool {
	pt := reflect.PointerTo(t)
	return pt.Implements(jsonUnmarshalerType) || pt.Implements(xmlUnmarshalerType) || pt.Implements(textUnmarshalerType)
}

// field returns the field's value in rv. When the path crosses an embedded
// pointer that is nil it returns the invalid Value: nothing is allocated until
// a value is to be stored.
func (f *fieldPlan) field(rv reflect.Value) reflect.Value {
	v := rv
	for _, i := range f.index {
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				return reflect.Value{}
			}
			v = v.Elem()
		}
		v = v.Field(i)
	}
	return v
}

// embedPtrError is a request value for a field behind a nil embedded pointer
// to an unexported struct type, which cannot be allocated. It is a mistake in
// the server's struct, so it is not answered 400.
type embedPtrError struct{ typ reflect.Type }

func (e *embedPtrError) Error() string {
	return "celeris: cannot bind into the embedded pointer to unexported struct type " + e.typ.String() + ": embed it by value or export the type"
}

// allocField is field, allocating the nil embedded pointers on the way. A nil
// pointer to an unexported struct type cannot be set, which is an error as it is
// in encoding/json.
func (f *fieldPlan) allocField(rv reflect.Value) (reflect.Value, error) {
	v := rv
	for _, i := range f.index {
		if v.Kind() == reflect.Pointer {
			if v.IsNil() {
				if !v.CanSet() {
					return reflect.Value{}, &embedPtrError{typ: v.Type().Elem()}
				}
				v.Set(reflect.New(v.Type().Elem()))
			}
			v = v.Elem()
		}
		v = v.Field(i)
	}
	return v, nil
}

// store converts vals into the field. A field behind a nil embedded pointer is
// converted aside and the pointers are allocated only once the conversion has
// succeeded, so a request that stores nothing allocates nothing.
// fromDefault tells a default from a request value: a default alone never
// reports a nil pointer to an unexported struct type, it leaves the field.
func (f *fieldPlan) store(rv reflect.Value, vals []string, fromDefault bool) error {
	if fv := f.field(rv); fv.IsValid() {
		return setFieldValue(fv, vals)
	}
	scratch := reflect.New(f.typ).Elem()
	if err := setFieldValue(scratch, vals); err != nil {
		return err
	}
	fv, err := f.allocField(rv)
	if err != nil {
		if fromDefault {
			return nil
		}
		return err
	}
	fv.Set(scratch)
	return nil
}

// applyDefaults applies the `default` tag of every field that one of the
// sources can fill. BindAll does it before the sources.
func applyDefaults(rv reflect.Value, p *structPlan) error {
	for k := range p.fields {
		f := &p.fields[k]
		if !f.hasDef {
			continue
		}
		for i, key := range f.keys {
			if key != "" {
				if err := applyDefault(rv, f, sourceTags[i], key); err != nil {
					return err
				}
				break
			}
		}
	}
	return nil
}

func applyDefault(rv reflect.Value, f *fieldPlan, tagName, key string) error {
	vals := dropEmpty(f.typ, []string{f.def})
	if len(vals) == 0 {
		return nil
	}
	if err := f.store(rv, vals, true); err != nil {
		// A bad default is a mistake in the struct, not in the request: a
		// bare BindError, answered 500.
		return &BindError{Field: f.name, Source: tagName, Key: key, Value: f.def, Err: err}
	}
	return nil
}

// bindStruct fills rv's fields tagged tagName from lookup.
func bindStruct(rv reflect.Value, tagName string, lookup lookupFunc, mode defaultMode) error {
	p := planFor(rv.Type())
	src := sourceIndex(tagName)
	if !p.hasKey[src] {
		return nil
	}
	for k := range p.fields {
		f := &p.fields[k]
		key := f.keys[src]
		if key == "" {
			continue
		}

		vals, present := lookup(key)
		if present {
			vals = dropEmpty(f.typ, vals)
			present = len(vals) > 0
		}
		if !present {
			if f.hasDef && mode == modeSource {
				if err := applyDefault(rv, f, tagName, key); err != nil {
					return err
				}
			}
			continue
		}

		if err := f.store(rv, vals, false); err != nil {
			return bindFailure(f, tagName, key, vals, err)
		}
	}
	return nil
}

// bindFailure is the error for a value that could not be stored: a client error
// (HTTPError 400 wrapping the BindError) when the value does not convert, a plain
// one when the struct is at fault.
func bindFailure(f *fieldPlan, tagName, key string, vals []string, err error) error {
	var embed *embedPtrError
	if errors.As(err, &embed) {
		return err
	}
	// strings.Join returns a single value as it is: a request string, a view
	// of the receive buffer on epoll and io_uring.
	value := strings.Join(vals, ",")
	if len(vals) == 1 {
		value = strings.Clone(value)
	}
	be := &BindError{Field: f.name, Source: tagName, Key: key, Value: value, Err: err}
	var unsupported *unsupportedFieldError
	if errors.As(err, &unsupported) {
		return be
	}
	return NewHTTPError(400, "celeris: invalid "+sourceNoun(tagName)+" "+strconv.Quote(key)).WithError(be)
}

func sourceNoun(source string) string {
	switch source {
	case "param":
		return "path parameter"
	case "query":
		return "query parameter"
	case "header":
		return "header"
	default:
		return "form field"
	}
}

// dropEmpty removes empty values for a field that is not a string: an empty
// value counts as absent, so a `default` applies and no conversion error
// arises. A string field keeps the empty string, and a bool keeps it too
// (a flag written without a value is true). It returns vals itself when
// nothing is dropped.
func dropEmpty(t reflect.Type, vals []string) []string {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if k := t.Kind(); k == reflect.String || k == reflect.Bool {
		return vals
	}
	n := 0
	for _, s := range vals {
		if s != "" {
			n++
		}
	}
	if n == len(vals) {
		return vals
	}
	out := make([]string, 0, n)
	for _, s := range vals {
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

// setFieldValue assigns vals to fv, converting to the field's type.
func setFieldValue(fv reflect.Value, vals []string) error {
	// Slices take every value ("?tag=a&tag=b").
	if fv.Kind() == reflect.Slice && fv.Type().Elem().Kind() != reflect.Uint8 {
		out := reflect.MakeSlice(fv.Type(), len(vals), len(vals))
		for i, s := range vals {
			if err := setScalar(out.Index(i), s); err != nil {
				return err
			}
		}
		fv.Set(out)
		return nil
	}
	if len(vals) == 0 {
		return nil
	}
	return setScalar(fv, vals[0])
}

func setScalar(fv reflect.Value, s string) error {
	// Pointer fields: allocate then fill, so an absent value stays nil and a
	// present-but-empty one is distinguishable.
	if fv.Kind() == reflect.Pointer {
		if fv.IsNil() {
			fv.Set(reflect.New(fv.Type().Elem()))
		}
		return setScalar(fv.Elem(), s)
	}

	// encoding.TextUnmarshaler wins over the built-in conversions so custom
	// types (uuid.UUID, netip.Addr, …) bind without special-casing here.
	if fv.CanAddr() {
		if tu, ok := fv.Addr().Interface().(encoding.TextUnmarshaler); ok {
			return tu.UnmarshalText([]byte(s))
		}
	}

	switch fv.Kind() {
	case reflect.String:
		fv.SetString(s)
		return nil

	case reflect.Bool:
		// Treat a bare flag ("?debug") as true, matching how query flags are
		// conventionally written.
		if s == "" {
			fv.SetBool(true)
			return nil
		}
		b, err := strconv.ParseBool(s)
		if err != nil {
			return err
		}
		fv.SetBool(b)
		return nil

	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		// time.Duration is an int64 but must parse as "1s", not 1000000000.
		if fv.Type() == reflect.TypeOf(time.Duration(0)) {
			d, err := time.ParseDuration(s)
			if err != nil {
				return err
			}
			fv.SetInt(int64(d))
			return nil
		}
		n, err := strconv.ParseInt(s, 10, fv.Type().Bits())
		if err != nil {
			return err
		}
		fv.SetInt(n)
		return nil

	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		n, err := strconv.ParseUint(s, 10, fv.Type().Bits())
		if err != nil {
			return err
		}
		fv.SetUint(n)
		return nil

	case reflect.Float32, reflect.Float64:
		f, err := strconv.ParseFloat(s, fv.Type().Bits())
		if err != nil {
			return err
		}
		fv.SetFloat(f)
		return nil

	default:
		return &unsupportedFieldError{typ: fv.Type()}
	}
}
