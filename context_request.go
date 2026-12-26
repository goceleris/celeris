package celeris

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"unsafe"

	"github.com/goceleris/celeris/internal/negotiate"
)

// Method returns the HTTP method.
func (c *Context) Method() string {
	if keptContextCheck {
		c.panicIfKept("Method")
	}
	return c.method
}

// SetMethod overrides the HTTP method. Used by method-override middleware
// running in Server.Pre().
func (c *Context) SetMethod(m string) {
	if keptContextCheck {
		c.panicIfKept("SetMethod")
	}
	c.method = m
}

// Path returns the request path without query string.
func (c *Context) Path() string {
	if keptContextCheck {
		c.panicIfKept("Path")
	}
	return c.path
}

// SetPath overrides the request path. This is useful in middleware that
// rewrites URLs (e.g. prefix stripping) before downstream handlers see the path.
func (c *Context) SetPath(p string) {
	if keptContextCheck {
		c.panicIfKept("SetPath")
	}
	c.path = p
}

// FullPath returns the matched route pattern (e.g. "/users/:id"). For a
// request no route matched, which the global middleware also sees, it is a
// sentinel no pattern can be, whatever answers the request (the 404 or 405,
// or a Use-mounted middleware serving its own path, such as healthcheck's
// /livez): "<unmatched>" for a path with no route, "<method-not-allowed>"
// for a path whose routes take other methods and "<options>" for the
// automatic OPTIONS answer. It is empty before routing (in [Server.Pre]
// middleware) and for a Context that did not come through the router.
func (c *Context) FullPath() string {
	if keptContextCheck {
		c.panicIfKept("FullPath")
	}
	return c.fullPath
}

// RawQuery returns the raw query string without the leading '?'.
// Returns empty string if the URL has no query component.
func (c *Context) RawQuery() string {
	if keptContextCheck {
		c.panicIfKept("RawQuery")
	}
	return c.rawQuery
}

// SetRawQuery overrides the raw query string. Any cached query parameters
// from a previous call to Query/QueryValues/QueryParams are invalidated.
//
// On a released Context (a goroutine kept it past its handler) it does
// nothing: the next request's acquire sets the query only when its path has
// one, so the value would reach that request (celeris#1598).
func (c *Context) SetRawQuery(q string) {
	if keptContextCheck {
		c.panicIfKept("SetRawQuery")
	}
	if c.released() {
		return
	}
	c.rawQuery = q
	if c.queryCached {
		c.extended = true
		c.queryCache = nil
		c.queryCached = false
		c.queryErr = nil
	}
}

// ContentLength returns the value of the Content-Length request header
// parsed as int64. Returns -1 if the header is absent or invalid.
func (c *Context) ContentLength() int64 {
	if keptContextCheck {
		c.panicIfKept("ContentLength")
	}
	cl := c.Header("content-length")
	if cl == "" {
		return -1
	}
	n, err := strconv.ParseInt(cl, 10, 64)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

// Header returns the value of the named request header. Keys are normalized
// to lowercase automatically (HTTP/2 mandates lowercase; the H1 parser
// normalizes to lowercase). A header sent in several fields returns the first,
// like [net/http.Header.Get]; the exception is Cookie: a request's cookie
// fields are joined into one with "; " before the handler runs, so
// Header("cookie") returns them all.
func (c *Context) Header(key string) string {
	if keptContextCheck {
		c.panicIfKept("Header")
	}
	// Fast path: most programmatic keys are already lowercase.
	needsLower := false
	for i := range len(key) {
		if key[i] >= 'A' && key[i] <= 'Z' {
			needsLower = true
			break
		}
	}
	if needsLower {
		key = strings.ToLower(key)
	}
	c.stream.MaterializeHeaders()
	for _, h := range c.stream.Headers {
		if h[0] == key {
			return h[1]
		}
	}
	return ""
}

// Param returns the value of a URL parameter by name. The value of a catch-all
// (*name) is the rest of the path with its leading slash: for /files/*rest,
// "/a/b" at /files/a/b and "/" at /files/.
//
// The value is as the client sent it, percent-encoded. Decode it with [url.PathUnescape].
func (c *Context) Param(key string) string {
	if keptContextCheck {
		c.panicIfKept("Param")
	}
	v, _ := c.params.Get(key)
	return v
}

// ParamInt returns a URL parameter parsed as an int.
// Returns an error if the parameter is missing or not a valid integer.
func (c *Context) ParamInt(key string) (int, error) {
	if keptContextCheck {
		c.panicIfKept("ParamInt")
	}
	v, ok := c.params.Get(key)
	if !ok {
		return 0, fmt.Errorf("celeris: param %q not found", key)
	}
	return strconv.Atoi(v)
}

// ParamInt64 returns a URL parameter parsed as an int64.
// Returns an error if the parameter is missing or not a valid integer.
func (c *Context) ParamInt64(key string) (int64, error) {
	if keptContextCheck {
		c.panicIfKept("ParamInt64")
	}
	v, ok := c.params.Get(key)
	if !ok {
		return 0, fmt.Errorf("celeris: param %q not found", key)
	}
	return strconv.ParseInt(v, 10, 64)
}

// ParamDefault returns the value of a URL parameter, or the default if absent or empty.
func (c *Context) ParamDefault(key, defaultValue string) string {
	if keptContextCheck {
		c.panicIfKept("ParamDefault")
	}
	v := c.Param(key)
	if v == "" {
		return defaultValue
	}
	return v
}

// Query returns the value of a query parameter by name.
//
// The first call scans the raw query string for the requested key
// directly — unescaped safe values (the common case) are returned as
// a substring of rawQuery with zero allocations. url.ParseQuery is
// only invoked lazily when [Context.QueryValues] / [Context.QueryParams]
// asks for the full map, after which subsequent Query calls hit the
// cached values.Get.
func (c *Context) Query(key string) string {
	if keptContextCheck {
		c.panicIfKept("Query")
	}
	if c.rawQuery == "" {
		return ""
	}
	if c.queryCached {
		return c.queryCache.Get(key)
	}
	return queryLookupSingle(c.rawQuery, key)
}

// queryLookupSingle scans raw for a key=value pair whose key matches
// name and returns the decoded value. Zero-alloc when the match has
// no %-escapes or + signs (the dominant shape for REST query
// strings); otherwise falls back to url.QueryUnescape on just the
// matched slot. Behaviour matches url.Values.Get — first match wins,
// absent key returns "".
func queryLookupSingle(raw, name string) string {
	for len(raw) > 0 {
		var kv string
		if i := strings.IndexByte(raw, '&'); i >= 0 {
			kv = raw[:i]
			raw = raw[i+1:]
		} else {
			kv = raw
			raw = ""
		}
		if kv == "" {
			continue
		}
		var k, v string
		if eq := strings.IndexByte(kv, '='); eq >= 0 {
			k, v = kv[:eq], kv[eq+1:]
		} else {
			k = kv
		}
		if k == name {
			return queryUnescapeValue(v)
		}
		if strings.IndexByte(k, '%') >= 0 || strings.IndexByte(k, '+') >= 0 {
			if uk, err := url.QueryUnescape(k); err == nil && uk == name {
				return queryUnescapeValue(v)
			}
		}
	}
	return ""
}

func queryUnescapeValue(v string) string {
	if v == "" {
		return ""
	}
	if strings.IndexByte(v, '%') < 0 && strings.IndexByte(v, '+') < 0 {
		return v
	}
	if u, err := url.QueryUnescape(v); err == nil {
		return u
	}
	return ""
}

// QueryDefault returns the value of a query parameter, or the default if absent
// or empty.
func (c *Context) QueryDefault(key, defaultValue string) string {
	if keptContextCheck {
		c.panicIfKept("QueryDefault")
	}
	v := c.Query(key)
	if v == "" {
		return defaultValue
	}
	return v
}

// QueryInt returns a query parameter parsed as an int.
// Returns the provided default value if the key is absent or not a valid integer.
func (c *Context) QueryInt(key string, defaultValue int) int {
	if keptContextCheck {
		c.panicIfKept("QueryInt")
	}
	v := c.Query(key)
	if v == "" {
		return defaultValue
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return defaultValue
	}
	return n
}

// QueryInt64 returns a query parameter parsed as an int64.
// Returns the provided default value if the key is absent or not a valid integer.
func (c *Context) QueryInt64(key string, defaultValue int64) int64 {
	if keptContextCheck {
		c.panicIfKept("QueryInt64")
	}
	v := c.Query(key)
	if v == "" {
		return defaultValue
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return defaultValue
	}
	return n
}

// QueryBool returns a query parameter parsed as a bool.
// Returns the provided default value if the key is absent or not a valid bool.
// Recognizes "true", "1", "yes" as true and "false", "0", "no" as false.
func (c *Context) QueryBool(key string, defaultValue bool) bool {
	if keptContextCheck {
		c.panicIfKept("QueryBool")
	}
	v := c.Query(key)
	if v == "" {
		return defaultValue
	}
	switch strings.ToLower(v) {
	case "true", "1", "yes":
		return true
	case "false", "0", "no":
		return false
	default:
		return defaultValue
	}
}

// parseQuery parses the raw query string once. url.ParseQuery drops a pair it
// cannot decode and reports the first such failure: the getters ignore it (they
// are forgiving), and the error is kept for [Context.BindQuery]. A
// url.EscapeError quotes the request string, which on epoll and io_uring is a
// view of the receive buffer, so the kept error is a copy of the same type.
func (c *Context) parseQuery() {
	c.extended = true
	var err error
	c.queryCache, err = url.ParseQuery(c.rawQuery)
	if ee, ok := err.(url.EscapeError); ok { //nolint:errorlint // ParseQuery returns the value itself
		err = url.EscapeError(strings.Clone(string(ee)))
	}
	c.queryErr = err
	c.queryCached = true
}

// QueryValues returns all values for the given query parameter key.
// Returns nil if the key is not present. A query string with a pair that does
// not decode (a bad %-escape, a ';') is read leniently: that pair is dropped
// and the others are returned. [Context.BindQuery] reports it as an error.
func (c *Context) QueryValues(key string) []string {
	if keptContextCheck {
		c.panicIfKept("QueryValues")
	}
	if c.rawQuery == "" {
		return nil
	}
	if !c.queryCached {
		c.parseQuery()
	}
	return c.queryCache[key]
}

// QueryParams returns all query parameters as url.Values.
func (c *Context) QueryParams() url.Values {
	if keptContextCheck {
		c.panicIfKept("QueryParams")
	}
	if c.rawQuery == "" {
		return nil
	}
	if !c.queryCached {
		c.parseQuery()
	}
	return c.queryCache
}

// Body returns the raw request body.
// The returned slice must not be modified or retained after the handler returns.
func (c *Context) Body() []byte {
	if keptContextCheck {
		c.panicIfKept("Body")
	}
	return c.stream.GetData()
}

// BodyCopy returns a copy of the request body that is safe to retain after
// the handler returns. Use this instead of Body() when the body must outlive
// the request lifecycle (e.g., for async processing or logging).
func (c *Context) BodyCopy() []byte {
	if keptContextCheck {
		c.panicIfKept("BodyCopy")
	}
	body := c.Body()
	if len(body) == 0 {
		return nil
	}
	cp := make([]byte, len(body))
	copy(cp, body)
	return cp
}

// BodyReader returns an io.Reader for the request body. This wraps the
// already-received body bytes.
func (c *Context) BodyReader() io.Reader {
	if keptContextCheck {
		c.panicIfKept("BodyReader")
	}
	return bytes.NewReader(c.Body())
}

// Bind auto-detects the request body format from the Content-Type header
// and deserializes it into v: application/xml and text/xml are decoded as
// XML, and every other content type, or none, as JSON. The media type is
// compared without regard to case and without its parameters, so
// "Application/XML; charset=utf-8" is XML. A form body
// (application/x-www-form-urlencoded or multipart/form-data) is not decoded
// as a form here: Bind would read it as JSON and fail, so use [Context.BindForm]
// for one, or [Context.BindAll], which routes a form body to the form binder.
// Bind reads the body only, and uses the encoding/json and encoding/xml field
// names, not the source tags below.
//
// Returns [ErrEmptyBody] if the body is empty. A body that does not decode is
// an [HTTPError] with status 400 that wraps the encoding/json or encoding/xml
// error: find it with errors.As. A v that is not a non-nil pointer is a
// mistake in the caller's code and comes back as the decoder's plain error.
// A body over [Config.MaxRequestBodySize] never reaches the handler: it is
// refused with 413.
//
// # Binding structs
//
// [Context.BindQuery], [Context.BindParams], [Context.BindHeader],
// [Context.BindForm] and [Context.BindAll] fill a struct from the request by
// field tag, all by the same rules:
//
//	type ListReq struct {
//	    ID    int      `param:"id"`
//	    Page  int      `query:"page"  default:"1"`
//	    Tags  []string `query:"tag"`
//	    Trace string   `header:"X-Request-Id"`
//	    Name  string   `form:"name"`
//	}
//
//	Sources and tags
//	  param:"name"   path parameter           Context.BindParams
//	  query:"name"   query string             Context.BindQuery
//	  header:"Name"  request header           Context.BindHeader, name matched without regard to case
//	  form:"name"    form body field          Context.BindForm
//	  (none)         JSON or XML body         Context.Bind, by the encoding/json and encoding/xml names
//	  default:"v"    value when no source supplied the field (a string, converted as the field's type;
//	                 not split at a comma). Only a field that also has a param, query, header or
//	                 form tag takes a default: a field only the body can fill (json or xml names) never does.
//	  "-" or no tag  the field is not bound by that source
//	  Tag options: the name of a param, query, header or form tag is the part before
//	  the first comma, as encoding/json reads a tag, and anything after it is ignored:
//	  query:"id,omitempty" binds the key "id". A tag with no name (query:",omitempty")
//	  binds nothing.
//	  Not a source: cookies. A cookie tag on a field is ignored, silently, by every
//	  binder including Context.BindAll: read one with Context.Cookie. There is also no
//	  required tag: put required and validation rules in the installed Validator
//	  (Context.Validate).
//
//	Field types
//	  string, bool, int*, uint*, float*, time.Duration (as "1s"), any type implementing
//	  encoding.TextUnmarshaler (time.Time, netip.Addr, uuid.UUID), a pointer to
//	  any of these, and a slice of them. A slice takes every value of a repeated key
//	  ("?tag=a&tag=b"; "a,b" is one value), and a scalar the first. A pointer is
//	  allocated when a value arrives and stays nil otherwise. Anything else
//	  (map, array, []byte, complex, a struct that is not embedded) is an unsupported
//	  field type. It is reported only when a request supplies a value for the field:
//	  a request that does not name it binds without error, so an unsupported tagged
//	  field can pass tests that never send it.
//
//	Embedded structs
//	  Embedding follows encoding/json. Fields are bound through an embedded struct,
//	  exported or not, and through an embedded struct pointer, which is allocated
//	  when a value is stored in a field behind it (and left nil otherwise). A nil
//	  pointer to an unexported struct type cannot be set: storing a request value
//	  behind it is an error (a default alone leaves it nil), as in encoding/json.
//	  A source tag "-" on the embedded struct itself leaves every field behind it
//	  out of that source, with no default applied, as json:"-" does in
//	  encoding/json; the other sources still bind them. An embedded Account tagged
//	  query:"-" form:"-" takes nothing from a query string or a form. A name in
//	  such a tag has no effect, unlike in encoding/json: the fields are promoted
//	  as if it were not there.
//	  A field is hidden by one that has the same key (for that source) at a
//	  shallower depth. A type is explored once, at the shallowest depth it is
//	  reached, so a struct that embeds a pointer to itself, or two that embed each
//	  other, bind only their first appearance. Where encoding/json drops fields at
//	  the same depth that have the same name, the binders bind them (a type
//	  reached by two embedding paths at one depth is bound through the first path
//	  only).
//
//	Empty values
//	  A key present with an empty value ("?id=") is absent for every field that is
//	  not a string: the default applies, no conversion error arises, a pointer
//	  stays nil, and an empty element of a slice is dropped. A string field keeps
//	  the empty string. A path parameter and a header cannot be told from absent
//	  when empty, so an empty one is absent for a string too.
//
//	Bool
//	  A bool takes exactly what strconv.ParseBool takes: 1, t, T, TRUE, true, True,
//	  0, f, F, FALSE, false, False. Anything else ("on", "yes", "maybe") is a
//	  conversion error. The one addition is the flag written without a value:
//	  "?debug", "?debug=" and "debug=" in a form are true (url.Values reads them
//	  alike), the exception to the empty-value rule. An empty header or path value
//	  is absent for a bool too.
//
//	Content types
//	  Context.BindAll reads a form body when the media type is
//	  application/x-www-form-urlencoded or multipart/form-data, compared without
//	  regard to case and without parameters (charset, boundary), and any other
//	  non-empty body through Context.Bind as above. Context.BindForm on any other
//	  content type finds no form values, and the fields keep their defaults.
//
//	Precedence and defaults
//	  When two sources supply a field, Context.BindAll lets the later one win:
//	  param, then query, then header, then form or body. The default applies only
//	  when no source supplied the field. A single-source binder applies the
//	  default when its own source lacks the key, so calling two of them on one
//	  struct lets the second's default replace the first's value: use BindAll.
//	  A duplicate key ("?n=1&n=2"): a slice takes every value (empty ones dropped
//	  unless its elements are strings or bools), a string or bool field binds the
//	  first value even when it is empty ("?name=&name=bob" binds "", "?f=&f=false"
//	  binds true), and any other scalar the first non-empty value.
//
//	Errors and status
//	  Answered 400, as an HTTPError wrapping the cause (errors.As finds the
//	  *BindError, the decoder error and the parse error):
//	    a value that does not convert (int "abc", int8 "300", uint "-1", bool "maybe",
//	    a bad time), in any source;
//	    a query string with a pair that does not decode (a bad %-escape, a ';'):
//	    Context.BindQuery and Context.BindAll report it, while Context.Query and
//	    Context.QueryValues stay lenient and drop the pair; the wrapped error is the
//	    one url.ParseQuery returned (a url.EscapeError for a bad escape);
//	    a form body that does not parse (Context.FormValue and the other getters stay
//	    lenient);
//	    a body that does not decode (Bind, BindJSON, BindXML);
//	    ErrEmptyBody, returned as itself, when a handler returns it.
//	  Answered 413: a body over Config.MaxRequestBodySize, before the handler runs.
//	  Answered 500, as plain errors: an unsupported field type, an invalid `default`
//	  tag, and a v that is not a non-nil struct pointer. They are mistakes in the
//	  server's code, not in the request.
//	  A malformed source is reported only if the struct binds from it. Context.BindQuery
//	  and Context.BindForm, called directly, always report it: the caller asked for that
//	  source. Context.BindAll reports a malformed query string only when some field has a
//	  query tag, a malformed form body only when some field has a form tag, and a body
//	  that does not decode unless the body decoders have nothing to set: every exported
//	  field is tagged json:"-" and xml:"-", and the type does not decode itself (does not
//	  implement json.Unmarshaler, xml.Unmarshaler or encoding.TextUnmarshaler, itself or
//	  by an embedded struct). Junk in a query string the struct
//	  never reads (a tracking parameter) does not fail the request.
//	  A binder returns the first error and leaves the fields it has already set.
//	  The net/http bridge (ToHandler) answers returned errors the same way.
//
// A string field set by a source is the request string itself, valid until
// the handler returns (see the package doc); copy it before anything keeps it.
func (c *Context) Bind(v any) error {
	if keptContextCheck {
		c.panicIfKept("Bind")
	}
	body := c.Body()
	if len(body) == 0 {
		return ErrEmptyBody
	}
	switch mediaType(c.Header("content-type")) {
	case "application/xml", "text/xml":
		return decodeError(v, "XML", xml.Unmarshal(body, v))
	default:
		return decodeError(v, "JSON", json.Unmarshal(body, v))
	}
}

// BindJSON deserializes the JSON request body into v.
// Returns [ErrEmptyBody] if the body is empty. A body that does not decode is
// an [HTTPError] with status 400 wrapping the encoding/json error, as for
// [Context.Bind].
func (c *Context) BindJSON(v any) error {
	if keptContextCheck {
		c.panicIfKept("BindJSON")
	}
	body := c.Body()
	if len(body) == 0 {
		return ErrEmptyBody
	}
	return decodeError(v, "JSON", json.Unmarshal(body, v))
}

// BindXML deserializes the XML request body into v.
// Returns [ErrEmptyBody] if the body is empty. A body that does not decode is
// an [HTTPError] with status 400 wrapping the encoding/xml error, as for
// [Context.Bind].
func (c *Context) BindXML(v any) error {
	if keptContextCheck {
		c.panicIfKept("BindXML")
	}
	body := c.Body()
	if len(body) == 0 {
		return ErrEmptyBody
	}
	return decodeError(v, "XML", xml.Unmarshal(body, v))
}

// mediaType returns the media type of a Content-Type value, without its
// parameters (charset, boundary) and lowercased: media types are
// case-insensitive. It does not allocate when the value is already lowercase.
func mediaType(ct string) string {
	mt, _, _ := strings.Cut(ct, ";")
	return asciiLower(strings.TrimSpace(mt))
}

func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; 'A' <= c && c <= 'Z' {
			return strings.ToLower(s)
		}
	}
	return s
}

// decodeError turns a failure to decode the request body into a 400: the
// client sent a body that is not what it declared. A v the decoder cannot fill
// at all (not a non-nil pointer) is the caller's mistake and stays the plain
// error, answered 500.
func decodeError(v any, format string, err error) error {
	if err == nil {
		return nil
	}
	if rv := reflect.ValueOf(v); rv.Kind() != reflect.Pointer || rv.IsNil() {
		return err
	}
	return NewHTTPError(400, "celeris: invalid "+format+" request body").WithError(err)
}

// Cookie returns the value of the named cookie from the request, or
// ErrNoCookie if not found. Values are returned as-is without decoding. A
// request that sends several Cookie fields (an HTTP/1.1 client may, though
// RFC 6265 §5.4 has it send one) reaches the handler as one field joined with
// "; ", as an HTTP/2 request's split cookie fields do, so every cookie is
// found; the earlier one wins when a name repeats.
func (c *Context) Cookie(name string) (string, error) {
	if keptContextCheck {
		c.panicIfKept("Cookie")
	}
	if !c.cookieCached {
		c.parseCookies()
	}
	for _, ck := range c.cookieCache {
		if ck[0] == name {
			return ck[1], nil
		}
	}
	return "", ErrNoCookie
}

func (c *Context) parseCookies() {
	c.extended = true
	c.cookieCached = true
	raw := c.Header("cookie")
	if raw == "" {
		return
	}
	for len(raw) > 0 {
		i := 0
		for i < len(raw) && (raw[i] == ' ' || raw[i] == ';') {
			i++
		}
		raw = raw[i:]
		if raw == "" {
			break
		}
		end := strings.IndexByte(raw, ';')
		var pair string
		if end < 0 {
			pair = raw
			raw = ""
		} else {
			pair = raw[:end]
			raw = raw[end+1:]
		}
		eq := strings.IndexByte(pair, '=')
		if eq < 0 {
			continue
		}
		c.cookieCache = append(c.cookieCache, [2]string{pair[:eq], pair[eq+1:]})
	}
}

// Scheme returns the request scheme ("http" or "https"). If [Context.SetScheme]
// has been called (typically by the proxy middleware), the override value is
// returned as set. Otherwise it is "https" when the request's :scheme
// pseudo-header is https (in any case) and "http" in every other case, a
// missing or unknown value included: on an h2c stream the client chooses
// :scheme freely, and a value Scheme passed through would reach every metric
// label, log field and URL built from it (celeris#924).
//
// To trust X-Forwarded-Proto from reverse proxies, use the proxy middleware
// which validates the header against trusted proxy networks before calling
// SetScheme.
func (c *Context) Scheme() string {
	if keptContextCheck {
		c.panicIfKept("Scheme")
	}
	if c.schemeOverride != "" {
		return c.schemeOverride
	}
	if scheme := c.Header(":scheme"); scheme == "https" || len(scheme) == 5 && strings.EqualFold(scheme, "https") {
		return "https"
	}
	return "http"
}

// SetScheme overrides the value returned by Scheme. This is useful in
// middleware that determines the actual scheme from trusted proxy headers
// (e.g., X-Forwarded-Proto) and wants downstream handlers to see the
// canonical value without re-parsing headers.
func (c *Context) SetScheme(scheme string) {
	if keptContextCheck {
		c.panicIfKept("SetScheme")
	}
	c.extended = true
	c.schemeOverride = strings.ToLower(strings.TrimSpace(scheme))
}

// ClientIP returns the client's IP address. If SetClientIP has been called,
// the override value is returned.
//
// ClientIP does not trust forwarding headers unless trusted proxies are
// configured. When [Config.TrustedProxies] is empty (the default), the
// result is the host part of the connection's peer address and the
// X-Forwarded-For and X-Real-Ip headers are ignored.
//
// When TrustedProxies is configured, the forwarding headers are read only if
// the immediate peer is itself inside those networks; a request from any other
// peer yields the peer address. For a trusted peer, the X-Forwarded-For chain
// is walked right-to-left, entries from trusted networks are skipped and the
// first untrusted IP is returned. A request may carry several X-Forwarded-For
// lines (a proxy that adds its own line leaves the one it received in front
// of it): they are read in order as one list, the last line last, and empty
// lines are ignored. If the request carries no X-Forwarded-For header,
// X-Real-Ip is used when it is an IP address; if it carries neither, or
// X-Real-Ip is not an address, or every X-Forwarded-For entry is trusted, the
// peer address is returned.
//
// Behind a reverse proxy, configure Config.TrustedProxies or install the
// proxy middleware, which validates the forwarding headers against its own
// trusted networks and calls [Context.SetClientIP].
//
// The result is empty only when the connection has no peer address.
func (c *Context) ClientIP() string {
	if keptContextCheck {
		c.panicIfKept("ClientIP")
	}
	if c.clientIPOverride != "" {
		return c.clientIPOverride
	}
	peer := c.peerHost()
	if c.trustedNets == nil || !c.trustedIP(net.ParseIP(peer)) {
		return peer
	}
	if xff := c.joinedHeader("x-forwarded-for"); xff != "" {
		return c.clientIPFromTrustedXFF(xff)
	}
	if xri := strings.TrimSpace(c.Header("x-real-ip")); net.ParseIP(xri) != nil {
		return xri
	}
	return peer
}

// joinedHeader returns every non-empty line of the named request header, in
// the order they arrived, joined with ",", which is how a list header sent in
// several lines reads as one (RFC 9110 section 5.3). key must be lowercase.
//
// Every engine delivers the lines of a name as separate entries of the
// stream's header list, in order (only Cookie is joined before the handler
// runs), so this walks that list, without the trailers an HTTP/2 client sent
// after the body (the list holds them too, after the request's own fields; a
// trailer is not a line of the request's header). A request with one
// non-empty line gets it back unchanged and allocates nothing; only two or more
// lines are joined.
func (c *Context) joinedHeader(key string) string {
	c.stream.MaterializeHeaders()
	return joinHeaderLines(c.stream.RequestFields(), key)
}

// joinHeaderLines is joinedHeader over a header list.
func joinHeaderLines(hdrs [][2]string, key string) string {
	first, n, size := "", 0, 0
	for _, h := range hdrs {
		if h[0] != key || h[1] == "" {
			continue
		}
		if n == 0 {
			first = h[1]
		}
		n++
		size += len(h[1])
	}
	if n < 2 {
		return first
	}
	var b strings.Builder
	b.Grow(size + n - 1)
	for _, h := range hdrs {
		if h[0] != key || h[1] == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte(',')
		}
		b.WriteString(h[1])
	}
	return b.String()
}

// trustedIP reports whether ip falls within the configured trusted proxy
// networks. A nil ip (an address that did not parse) is not trusted.
//
// IPv4-mapped IPv6 (::ffff:x.x.x.x) and IPv4-compatible IPv6 (::x.x.x.x,
// deprecated RFC 4291) are also matched as IPv4 so that trusted nets in either
// form match correctly. Go's IP.To4() handles both forms. net.IPNet.Contains
// does not cross-match 4-byte and 16-byte representations, so both are checked.
func (c *Context) trustedIP(ip net.IP) bool {
	if ip == nil {
		return false
	}
	ip4 := ip.To4()
	for _, n := range c.trustedNets {
		if n.Contains(ip) || (ip4 != nil && n.Contains(ip4)) {
			return true
		}
	}
	return false
}

// peerHost returns the host part of the connection's peer address, or the
// address unchanged when it has no port.
func (c *Context) peerHost() string {
	addr := c.RemoteAddr()
	if host, _, err := net.SplitHostPort(addr); err == nil {
		return host
	}
	return addr
}

// clientIPFromTrustedXFF walks the XFF chain right-to-left, skipping IPs that
// fall within the configured trusted proxy networks. Returns the first
// untrusted IP, or falls back to the peer address if all are trusted.
func (c *Context) clientIPFromTrustedXFF(xff string) string {
	parts := strings.Split(xff, ",")
	for i := len(parts) - 1; i >= 0; i-- {
		raw := strings.TrimSpace(parts[i])
		if raw == "" {
			continue
		}
		ip := net.ParseIP(raw)
		if ip == nil {
			// Malformed entry: do not skip into client-controlled
			// entries further left. Fall back to the peer address.
			return c.peerHost()
		}
		if !c.trustedIP(ip) {
			return raw
		}
	}
	// All XFF entries are trusted proxies; fall back to remote peer.
	return c.peerHost()
}

// SetClientIP overrides the value returned by ClientIP. This is useful in
// middleware that validates and extracts the real client IP from trusted proxy
// headers, so downstream handlers see the canonical IP.
func (c *Context) SetClientIP(ip string) {
	if keptContextCheck {
		c.panicIfKept("SetClientIP")
	}
	c.extended = true
	c.clientIPOverride = ip
}

// BasicAuth extracts HTTP Basic Authentication credentials from the
// Authorization header. Returns the username, password, and true if valid
// credentials are present; otherwise returns zero values and false.
func (c *Context) BasicAuth() (username, password string, ok bool) {
	if keptContextCheck {
		c.panicIfKept("BasicAuth")
	}
	auth := c.Header("authorization")
	if auth == "" {
		return
	}
	// RFC 7617: scheme comparison is case-insensitive.
	// Inline ASCII fold avoids allocation from strings.EqualFold.
	if len(auth) < 6 ||
		auth[0]|0x20 != 'b' ||
		auth[1]|0x20 != 'a' ||
		auth[2]|0x20 != 's' ||
		auth[3]|0x20 != 'i' ||
		auth[4]|0x20 != 'c' ||
		auth[5] != ' ' {
		return
	}
	payload := auth[6:]
	var buf [128]byte
	if base64.StdEncoding.DecodedLen(len(payload)) > len(buf) {
		return
	}
	n, err := base64.StdEncoding.Decode(buf[:],
		unsafe.Slice(unsafe.StringData(payload), len(payload)))
	if err != nil {
		return
	}
	i := bytes.IndexByte(buf[:n], ':')
	if i < 0 {
		return
	}
	decoded := string(buf[:n])
	return decoded[:i], decoded[i+1:], true
}

// FormValue returns the first value for the named form field.
// Parses the request body on first call (url-encoded or multipart).
func (c *Context) FormValue(name string) string {
	if keptContextCheck {
		c.panicIfKept("FormValue")
	}
	if err := c.parseForm(); err != nil {
		return ""
	}
	return c.formValues.Get(name)
}

// FormValueOK returns the first value for the named form field plus a boolean
// indicating whether the field was present. Unlike FormValue, callers can
// distinguish a missing field from an empty value.
func (c *Context) FormValueOK(name string) (string, bool) {
	if keptContextCheck {
		c.panicIfKept("FormValueOK")
	}
	if err := c.parseForm(); err != nil {
		return "", false
	}
	vs, ok := c.formValues[name]
	if !ok || len(vs) == 0 {
		return "", false
	}
	return vs[0], true
}

// FormValues returns all values for the named form field.
func (c *Context) FormValues(name string) []string {
	if keptContextCheck {
		c.panicIfKept("FormValues")
	}
	if err := c.parseForm(); err != nil {
		return nil
	}
	return c.formValues[name]
}

// FormFile returns the first file for the named form field.
// Returns [HTTPError] with status 400 if the request is not multipart or
// the field is missing.
func (c *Context) FormFile(name string) (multipart.File, *multipart.FileHeader, error) {
	if keptContextCheck {
		c.panicIfKept("FormFile")
	}
	if err := c.parseForm(); err != nil {
		return nil, nil, err
	}
	if c.multipartForm == nil {
		return nil, nil, NewHTTPError(400, "celeris: request is not multipart")
	}
	files := c.multipartForm.File[name]
	if len(files) == 0 {
		return nil, nil, NewHTTPError(400, "celeris: file not found")
	}
	f, err := files[0].Open()
	if err != nil {
		return nil, nil, err
	}
	return f, files[0], nil
}

// MultipartForm returns the parsed multipart form, including file uploads.
// Returns [HTTPError] with status 400 if the request is not multipart.
func (c *Context) MultipartForm() (*multipart.Form, error) {
	if keptContextCheck {
		c.panicIfKept("MultipartForm")
	}
	if err := c.parseForm(); err != nil {
		return nil, err
	}
	if c.multipartForm == nil {
		return nil, NewHTTPError(400, "celeris: request is not multipart")
	}
	return c.multipartForm, nil
}

func (c *Context) parseForm() error {
	if c.formParsed {
		return c.formErr
	}
	c.extended = true
	c.formParsed = true
	err := c.parseFormBody()
	c.formErr = err
	return err
}

func (c *Context) parseFormBody() error {
	ct := c.Header("content-type")
	mediaType, mparams, _ := mime.ParseMediaType(ct)
	body := c.Body()
	switch mediaType {
	case "multipart/form-data":
		boundary := mparams["boundary"]
		if boundary == "" {
			return NewHTTPError(400, "celeris: missing multipart boundary")
		}
		r := multipart.NewReader(bytes.NewReader(body), boundary)
		limit := c.maxFormSize
		if limit < 0 {
			limit = math.MaxInt64
		}
		form, err := r.ReadForm(limit)
		if err != nil {
			return NewHTTPError(400, "celeris: invalid multipart form").WithError(err)
		}
		c.multipartForm = form
		c.formValues = make(url.Values, len(form.Value))
		for k, vs := range form.Value {
			c.formValues[k] = vs
		}
	case "application/x-www-form-urlencoded":
		vals, err := url.ParseQuery(string(body))
		if err != nil {
			return NewHTTPError(400, "celeris: invalid form data").WithError(err)
		}
		c.formValues = vals
	}
	// Unknown / missing content-type: leave c.formValues nil; url.Values's
	// methods (Get, len, index) all handle nil safely, so FormValue /
	// FormValueOK work unchanged — skipping the make() saves one alloc per
	// FormValue call on requests without a form body (e.g., the
	// methodoverride header-only path).
	return nil
}

// RequestHeaders returns all request headers as key-value pairs. Treat the
// slice as read-only and valid until the handler returns: on HTTP/1.1 it is
// the request's own header slice (on HTTP/2 a copy of it), and on epoll,
// io_uring and Adaptive the names and values are views of the connection's
// receive buffer (see the package documentation). Copy what you keep.
func (c *Context) RequestHeaders() [][2]string {
	if keptContextCheck {
		c.panicIfKept("RequestHeaders")
	}
	return c.stream.GetHeaders()
}

// RemoteAddr returns the TCP peer address (e.g. "192.168.1.1:54321").
// Returns empty string if unavailable.
func (c *Context) RemoteAddr() string {
	if keptContextCheck {
		c.panicIfKept("RemoteAddr")
	}
	return c.stream.RemoteAddr
}

// Host returns the request host from the :authority pseudo-header (HTTP/2)
// or the Host header (HTTP/1.1). If SetHost has been called, the override
// value is returned instead.
func (c *Context) Host() string {
	if keptContextCheck {
		c.panicIfKept("Host")
	}
	if c.hostOverride != "" {
		return c.hostOverride
	}
	// H1 dispatch primes Stream.Authority directly; skip the
	// MaterializeHeaders + linear scan for the common case.
	if c.stream.Authority != "" {
		return c.stream.Authority
	}
	if h := c.Header(":authority"); h != "" {
		return h
	}
	return c.Header("host")
}

// SetHost overrides the value returned by Host. This is useful in middleware
// that normalizes the host (e.g., stripping port, applying X-Forwarded-Host).
func (c *Context) SetHost(host string) {
	if keptContextCheck {
		c.panicIfKept("SetHost")
	}
	c.extended = true
	c.hostOverride = host
}

// IsWebSocket returns true if the request is a WebSocket upgrade.
func (c *Context) IsWebSocket() bool {
	if keptContextCheck {
		c.panicIfKept("IsWebSocket")
	}
	return strings.EqualFold(c.Header("upgrade"), "websocket")
}

// IsTLS returns true if the request was made over TLS.
func (c *Context) IsTLS() bool {
	if keptContextCheck {
		c.panicIfKept("IsTLS")
	}
	return c.Scheme() == "https"
}

// Protocol returns the HTTP protocol version: "1.1" for HTTP/1.1 or "2"
// for HTTP/2. Values match the OTel network.protocol.version convention.
func (c *Context) Protocol() string {
	if keptContextCheck {
		c.panicIfKept("Protocol")
	}
	if c.stream.ProtoMajor() == 1 {
		return "1.1"
	}
	return "2"
}

// AcceptsEncodings returns the best matching encoding from the Accept-Encoding
// header, or empty string if none match. The response then depends on
// Accept-Encoding, so it adds Accept-Encoding to the response's Vary header
// (once), as [Context.Negotiate] does for Accept.
//
// Each encoding is weighed by the most specific entry of the header that
// names it: "*" stands only for the encodings the header does not list
// (RFC 9110 12.5.3), so "gzip, *;q=0" accepts gzip and nothing else, and
// "gzip;q=0, *" accepts everything but gzip. A weight of q=0 refuses; the
// name of the weight, "q" or "Q", is not case-sensitive. Of the encodings with
// the highest weight, the one whose entry comes first in the header wins, and
// then the first offer: "*, gzip" gives gzip for [gzip, br] and br for
// [br, gzip]. The deprecated names "x-gzip" and "x-compress" are read as
// "gzip" and "compress" (RFC 9110 8.4.1.3), in the header and in the offers:
// "x-gzip" accepts the offer "gzip", and "gzip;q=0, *" refuses it whichever
// name the client used. A parameter other than the weight on an entry
// ("gzip;foo=1") ranks that entry below the same coding written without one.
func (c *Context) AcceptsEncodings(offers ...string) string {
	if keptContextCheck {
		c.panicIfKept("AcceptsEncodings")
	}
	c.varyOn("Accept-Encoding")
	return negotiate.Accept(c.Header("accept-encoding"), offers)
}

// AcceptsLanguages returns the best matching language from the Accept-Language
// header, or empty string if none match. The response then depends on
// Accept-Language, so it adds Accept-Language to the response's Vary header
// (once), as [Context.Negotiate] does for Accept.
//
// Each language is weighed by the most specific entry of the header that
// matches it, as for [Context.AcceptsEncodings]: "*;q=0, en" accepts en and
// nothing else, and "en;q=0, *" accepts everything but en. A weight of q=0
// refuses; the name of the weight, "q" or "Q", is not case-sensitive.
func (c *Context) AcceptsLanguages(offers ...string) string {
	if keptContextCheck {
		c.panicIfKept("AcceptsLanguages")
	}
	c.varyOn("Accept-Language")
	return negotiate.Accept(c.Header("accept-language"), offers)
}
