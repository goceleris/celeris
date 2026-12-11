// Package hdrcopy copies the header map a net/http handler or middleware left
// into a celeris response, with the replace-first-then-add rule. It is shared
// by celeris.Adapt and middleware/adapters, so both put the same header on the
// wire for the same net/http header map.
package hdrcopy

import (
	"net/http"
	"slices"
	"strings"
)

// Writer is the part of *celeris.Context the copy uses.
type Writer interface {
	SetHeader(key, value string)
	AddHeader(key, value string)
}

// AppendOnly reports whether the lowercase header name lk carries several
// lines by design, so a value in the net/http header map is appended to the
// lines on the response instead of replacing them: a net/http handler cannot
// tell Add from Set once it has run, and dropping a cookie or a Vary value a
// middleware set would be worse than a repeated line.
func AppendOnly(lk string) bool {
	switch lk {
	case "set-cookie", "vary", "link", "warning", "www-authenticate",
		"proxy-authenticate", "via", "server-timing":
		return true
	}
	return false
}

// HopByHop reports whether the lowercase header name lk belongs to one
// connection, not to the message, so it must not travel from a net/http
// handler's header map to a celeris response: HTTP/2 rejects them on a
// response (RFC 9113 8.2.2), and a copied "Connection: close" made the bridge
// send the line while it kept the connection open. net/http's server consumes
// Connection itself and httputil.ReverseProxy strips these names, so only a
// hand-written handler could put one there. Transfer-Encoding is listed with
// them; [Copy] skips it as framing as well.
func HopByHop(lk string) bool {
	switch lk {
	case "connection", "keep-alive", "proxy-connection", "upgrade", "te", "trailer",
		"transfer-encoding":
		return true
	}
	return false
}

// Copy writes the header map h to dst. For each name the first value replaces
// what dst holds (as the handler's Header().Set does) and the others are added,
// except for append-only names (see [AppendOnly]), whose values are all added.
// Names are compared after lowercasing and after CR, LF and NUL are stripped
// (the form the response stores), and names that differ only in case count as
// one name, so exactly one of them replaces. An empty value list leaves the
// response's header as it is.
//
// Content-Length and Transfer-Encoding are never copied: the response writer
// frames the body it sends, and a copied figure or encoding (a handler's idea
// of the length, "chunked") would add a second, conflicting framing.
//
// The hop-by-hop names (see [HopByHop]) are never copied either: they describe
// a connection, not a message. A handler's "Connection: close" is dropped with
// them, so the bridge does not send it while it keeps the connection open.
//
// With takeContentType, Content-Type is not written either: Copy returns its
// first value for the caller to pass to Context.Blob, which writes the
// response's content type itself, and to drop the Content-Type a middleware set
// earlier. Otherwise Content-Type is copied like any other name (it replaces
// the first Content-Type line the response holds) and the result is empty.
func Copy(dst Writer, h http.Header, takeContentType bool) (contentType string) {
	var buf [8]string
	replaced := buf[:0]
	for key, values := range h {
		lk := lowerKey(key)
		if lk == "content-length" || HopByHop(lk) {
			continue
		}
		if takeContentType && lk == "content-type" {
			if len(values) > 0 {
				contentType = values[0]
			}
			continue // Blob sets content-type from its parameter
		}
		if len(values) > 0 && !AppendOnly(lk) && !slices.Contains(replaced, lk) {
			dst.SetHeader(lk, values[0])
			replaced = append(replaced, lk)
			values = values[1:]
		}
		for _, v := range values {
			dst.AddHeader(lk, v)
		}
	}
	return contentType
}

// lowerKey lowercases s and strips CR, LF and NUL, without allocating when s
// is already lowercase and clean.
func lowerKey(s string) string {
	upper := false
	for i := range len(s) {
		c := s[i]
		if c == '\r' || c == '\n' || c == 0 {
			return strings.ToLower(strings.Map(dropCtl, s))
		}
		if c >= 'A' && c <= 'Z' {
			upper = true
		}
	}
	if upper {
		return strings.ToLower(s)
	}
	return s
}

func dropCtl(r rune) rune {
	if r == '\r' || r == '\n' || r == 0 {
		return -1
	}
	return r
}
