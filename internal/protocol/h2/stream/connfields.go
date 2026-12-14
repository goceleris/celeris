package stream

import "strings"

// Response fields that describe one HTTP/1.1 connection, which HTTP/2 must not
// carry (celeris#1695, celeris#1712). The native engines' HTTP/2 writer
// (internal/conn) and the std engine and ToHandler (internal/engine/std) share
// this one classification.

// ConnectionSpecific reports whether an HTTP/2 message must not carry the field
// name with value: the connection-specific fields of RFC 9113 section 8.2.2,
// which make a response malformed (a client resets the stream). "te" is allowed
// with the value "trailers" only. Names are matched without regard to case. The
// length test keeps the cost of any other field to one jump.
func ConnectionSpecific(name, value string) bool {
	switch len(name) {
	case len("te"):
		return strings.EqualFold(name, "te") && !strings.EqualFold(value, "trailers")
	case len("upgrade"):
		return strings.EqualFold(name, "upgrade")
	case len("connection"): // and len("keep-alive")
		return strings.EqualFold(name, "connection") || strings.EqualFold(name, "keep-alive")
	case len("proxy-connection"):
		return strings.EqualFold(name, "proxy-connection")
	case len("transfer-encoding"):
		return strings.EqualFold(name, "transfer-encoding")
	}
	return false
}

// connSpecificFirst is indexed by the length of a name: bit k is set when a
// name of that length can be connection-specific and its first byte is the
// letter 'a'+k in either case. The six names: te and transfer-encoding start
// with t, upgrade with u, connection with c, keep-alive with k, proxy-connection
// with p. A length no name has is 0.
var connSpecificFirst = [...]uint32{
	len("te"):                1 << ('t' - 'a'),
	len("upgrade"):           1 << ('u' - 'a'),
	len("connection"):        1<<('c'-'a') | 1<<('k'-'a'), // and len("keep-alive")
	len("proxy-connection"):  1 << ('p' - 'a'),
	len("transfer-encoding"): 1 << ('t' - 'a'),
}

// MayBeConnectionSpecific reports whether ConnectionSpecific can be true for
// name, from its length and first byte alone: a load, a shift and a test, which
// the compiler inlines. It never reports false for a name ConnectionSpecific
// matches, and reports true for some that it does not (":status" is no longer
// one of them; "tx" and "upgrad_" are); ConnectionSpecific decides.
//
// Setting bit 0x20 of the first byte is exact for the first letters: the only
// bytes that become 't', 'u', 'c', 'k' or 'p' are that letter and its upper case
// (two bytes that differ in bit 0x20 only), and a shift count of 26 or more, as
// from any byte that is not a letter, finds no bit. strings.EqualFold matches the
// six ASCII names only with the same ASCII letters in either case: the other
// characters that it folds onto them, U+212A (Kelvin sign) onto k and U+017F
// (long s) onto s, are more than one byte long, so a name that has one has more
// bytes than the rune count of the name it would match, and never has the
// length of any of the six.
func MayBeConnectionSpecific(name string) bool {
	n := len(name)
	if n == 0 || n >= len(connSpecificFirst) {
		return false
	}
	return connSpecificFirst[n]>>(uint(name[0]|0x20)-'a')&1 != 0
}

// ConnectionLists reports whether token is a member of the comma-separated
// value of any connection field in headers, without regard to case.
func ConnectionLists(headers [][2]string, token string) bool {
	for _, h := range headers {
		if len(h[0]) != len("connection") || !strings.EqualFold(h[0], "connection") {
			continue
		}
		for member := range strings.SplitSeq(h[1], ",") {
			if strings.EqualFold(strings.Trim(member, " \t"), token) {
				return true
			}
		}
	}
	return false
}

// OmittedOverH2 reports whether the HTTP/2 writer leaves the field name: value
// out of a header block built from headers: it is connection-specific, or a
// connection field of the same message names it (RFC 9110 section 7.6.1). A
// pseudo-header is never left out.
func OmittedOverH2(headers [][2]string, name, value string) bool {
	if name == "" || name[0] == ':' {
		return false
	}
	return ConnectionSpecific(name, value) || ConnectionLists(headers, name)
}
