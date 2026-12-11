package conn

import "strings"

// Response fields that describe one HTTP/1.1 connection, which HTTP/2 must not
// carry (celeris#1695).

// connectionSpecific reports whether an HTTP/2 message must not carry the field
// name with value: the connection-specific fields of RFC 9113 section 8.2.2,
// which make a response malformed (a client resets the stream). "te" is allowed
// with the value "trailers" only. Names are matched without regard to case. The
// length test keeps the cost of any other field to one jump.
func connectionSpecific(name, value string) bool {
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

// connectionLists reports whether token is a member of the comma-separated
// value of any connection field in headers, without regard to case.
func connectionLists(headers [][2]string, token string) bool {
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

// omittedOverH2 reports whether the HTTP/2 writer leaves the field name: value
// out of a header block built from headers: it is connection-specific, or a
// connection field of the same message names it (RFC 9110 section 7.6.1). A
// pseudo-header is never left out.
func omittedOverH2(headers [][2]string, name, value string) bool {
	if name == "" || name[0] == ':' {
		return false
	}
	return connectionSpecific(name, value) || connectionLists(headers, name)
}
