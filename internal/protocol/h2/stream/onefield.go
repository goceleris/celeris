package stream

import "strings"

// OneOfEach is the header list of a whole response that named content-type or
// content-length more than once, with one line of each (celeris#1811). A writer
// that knows its body names its own first (Context.Blob), and the fields the
// handler set follow:
//
//   - content-type: the last one, so a type the handler set wins over the
//     writer's;
//   - content-length: the first one, the writer's own, which is the body's.
//     Except on a HEAD whose first is "0", an answer with no body written: that
//     one keeps the length the handler declared for the GET.
//
// The HTTP/1 writers come here only when they meet a second line, and it is a
// new list: headers is not changed.
//
//go:noinline
func OneOfEach(headers [][2]string, head bool) [][2]string {
	length, kind := -1, -1
	for i, h := range headers {
		switch {
		case strings.EqualFold(h[0], "content-type"):
			kind = i
		case strings.EqualFold(h[0], "content-length"):
			if length < 0 || (head && headers[length][1] == "0") {
				length = i
			}
		}
	}
	out := make([][2]string, 0, len(headers))
	for i, h := range headers {
		if i != kind && strings.EqualFold(h[0], "content-type") {
			continue
		}
		if i != length && strings.EqualFold(h[0], "content-length") {
			continue
		}
		out = append(out, h)
	}
	// The HTTP/1 writer takes a list of two that ends in content-length for
	// the writer's own, and reads the first field as the content-type without
	// reading its name. Another field there would go out renamed: the length
	// goes first, which leaves the order of unrelated names to no one.
	if len(out) == 2 && strings.EqualFold(out[1][0], "content-length") && !strings.EqualFold(out[0][0], "content-type") {
		out[0], out[1] = out[1], out[0]
	}
	return out
}

// NamesTwice reports whether headers names content-type or content-length more
// than once: the lists OneOfEach is for (celeris#1811).
func NamesTwice(headers [][2]string) bool {
	var kind, length bool
	for _, h := range headers {
		switch {
		case len(h[0]) == len("content-type") && strings.EqualFold(h[0], "content-type"):
			if kind {
				return true
			}
			kind = true
		case len(h[0]) == len("content-length") && strings.EqualFold(h[0], "content-length"):
			if length {
				return true
			}
			length = true
		}
	}
	return false
}
