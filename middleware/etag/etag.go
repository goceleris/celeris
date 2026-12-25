package etag

import (
	"hash/crc32"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/ctxkit"
)

// compressibleKey is the context key under which etag, and middleware/static,
// mark a response whose strong tag is a hash of the identity bytes, for
// middleware/compress (celeris#888 item 36): it weakens that tag on the 200 it
// encodes, and needs the mark to give the 304 the tag the 200 carries (RFC 9110
// 15.4.5). compress has its own copy of the string. The key is part of no API.
const compressibleKey = "celeris.compressible-representation"

// representation is the mark: the size and content type of the body the strong
// tag describes, which compress decides on whether it encodes it.
type representation struct {
	size        int
	contentType string
}

// CompressibleRepresentation answers middleware/compress.
func (r *representation) CompressibleRepresentation() (size int, contentType string) {
	return r.size, r.contentType
}

// compressActiveKey is the key compress sets when it has negotiated an encoding
// for the request and buffers the response (compress has its own copy).
const compressActiveKey = "celeris.compress.active"

// markCompressible marks the response that carries the strong tag, when
// compress in front negotiated an encoding for the request (it sets
// compressActiveKey: without it nothing weakens the tag, and the mark would
// cost a map store and an allocation for nothing). A weak tag, which compress
// does not change, and a 206, which it sends as it is, need none.
func markCompressible(c *celeris.Context, status int, tag string, body []byte) {
	if status == 206 || tag == "" || tag[0] == 'W' {
		return
	}
	if _, ok := c.Get(compressActiveKey); !ok {
		return
	}
	c.Set(compressibleKey, &representation{size: len(body), contentType: c.ResponseContentType()})
}

// New creates an ETag middleware with the given config.
//
// Composition: when a downstream handler or middleware (e.g.
// middleware/static) already sets an "etag" response header, this
// middleware reuses that tag instead of computing its own. The body hash
// is only computed when no ETag is present. This means etag(static(...))
// emits exactly one ETag header — the mtime/size form static computed —
// and no double tagging occurs.
func New(config ...Config) celeris.HandlerFunc {
	var cfg Config
	if len(config) > 0 {
		cfg = config[0]
	}

	var skip celeris.SkipHelper
	skip.Init(cfg.SkipPaths, cfg.Skip)

	strong := cfg.Strong
	hashFunc := cfg.HashFunc

	return func(c *celeris.Context) error {
		if skip.ShouldSkip(c) {
			return c.Next()
		}

		m := c.Method()
		if m != "GET" && m != "HEAD" {
			return c.Next()
		}

		c.BufferResponse()
		err := c.Next()

		// A request detached or taken over below, with nothing buffered, is
		// not this middleware's to flush: FlushResponse would give
		// ErrResponseWritten, which marks a detached request failed and cuts
		// its stream.
		if ctxkit.TakenUnbuffered(c) {
			return err
		}

		status := c.ResponseStatus()
		body := c.ResponseBody()

		if status < 200 || status >= 300 || len(body) == 0 {
			if ferr := c.FlushResponse(); ferr != nil && err == nil {
				err = ferr
			}
			return err
		}

		// Check if handler already set an etag header.
		existingTag := ""
		for _, h := range c.ResponseHeaders() {
			if h[0] == "etag" {
				existingTag = h[1]
				break
			}
		}

		// A 206's body is one part of the representation: its hash is not
		// the representation's tag, and a 304 for it would answer a ranged
		// request with a validator nobody can hold (celeris#832). It is never
		// hashed. A tag the handler set is the representation's, and
		// If-None-Match is evaluated against it as for a full response
		// (before the range, RFC 9110 §13.2.2); without one, the 206 goes
		// through untouched.
		if status == 206 && existingTag == "" {
			if ferr := c.FlushResponse(); ferr != nil && err == nil {
				err = ferr
			}
			return err
		}

		var tag string
		if existingTag != "" {
			tag = existingTag
		} else if hashFunc != nil {
			opaque := hashFunc(body)
			tag = formatETag(opaque, !strong)
		} else {
			// Inline CRC-32 ETag formatting: the [14]byte buffer lives on
			// the closure's stack frame, avoiding the heap escape that a
			// returned-string helper would cause.
			checksum := crc32.ChecksumIEEE(body)
			var tagBuf [14]byte
			n := writeCRC32ETag(&tagBuf, checksum, !strong)
			tag = string(tagBuf[:n])
		}

		markCompressible(c, status, tag, body)

		inm := c.Header("if-none-match")
		if inm != "" && etagMatch(inm, tag) {
			if existingTag == "" {
				c.SetHeader("etag", tag)
			}
			c.DiscardBufferedResponse()
			if status == 206 {
				// The 206's Content-Range describes a part, which a 304
				// does not carry (RFC 9110 14.4: it belongs to 206 and 416).
				dropContentRange(c)
			}
			if nerr := c.NoContent(304); nerr != nil && err == nil {
				err = nerr
			}
			return err
		}

		if existingTag == "" {
			c.SetHeader("etag", tag)
		}
		if ferr := c.FlushResponse(); ferr != nil && err == nil {
			err = ferr
		}
		return err
	}
}

// dropContentRange removes the content-range response header, if set. It
// rebuilds the list only when the header is there, so the common 304 is
// untouched.
func dropContentRange(c *celeris.Context) {
	hs := c.ResponseHeaders()
	found := false
	for _, h := range hs {
		if h[0] == "content-range" {
			found = true
			break
		}
	}
	if !found {
		return
	}
	rebuilt := make([][2]string, 0, len(hs)-1)
	for _, h := range hs {
		if h[0] != "content-range" {
			rebuilt = append(rebuilt, h)
		}
	}
	c.SetResponseHeaders(rebuilt)
}

// hexDigit returns the lowercase hex character for the low 4 bits of b.
func hexDigit(b byte) byte {
	b &= 0x0F
	if b < 10 {
		return '0' + b
	}
	return 'a' + b - 10
}

// writeCRC32ETag writes a CRC-32 ETag into dst and returns the number of
// bytes written. The caller owns the buffer so it stays on the caller's
// stack, avoiding the heap escape that a returned-string helper would cause.
func writeCRC32ETag(dst *[14]byte, checksum uint32, weak bool) int {
	off := 0
	if weak {
		dst[0] = 'W'
		dst[1] = '/'
		dst[2] = '"'
		off = 3
	} else {
		dst[0] = '"'
		off = 1
	}
	dst[off] = hexDigit(byte(checksum >> 28))
	dst[off+1] = hexDigit(byte(checksum >> 24))
	dst[off+2] = hexDigit(byte(checksum >> 20))
	dst[off+3] = hexDigit(byte(checksum >> 16))
	dst[off+4] = hexDigit(byte(checksum >> 12))
	dst[off+5] = hexDigit(byte(checksum >> 8))
	dst[off+6] = hexDigit(byte(checksum >> 4))
	dst[off+7] = hexDigit(byte(checksum))
	dst[off+8] = '"'
	return off + 9
}

// formatETag formats an opaque-tag string as an ETag value.
func formatETag(opaque string, weak bool) string {
	if weak {
		return `W/"` + opaque + `"`
	}
	return `"` + opaque + `"`
}

// opaqueTag strips the W/ prefix and quotes from an ETag value.
// Returns the opaque-tag for weak comparison per RFC 7232 Section 2.3.2.
func opaqueTag(etag string) string {
	if len(etag) >= 4 && etag[0] == 'W' && etag[1] == '/' {
		etag = etag[2:]
	}
	if len(etag) >= 2 && etag[0] == '"' && etag[len(etag)-1] == '"' {
		return etag[1 : len(etag)-1]
	}
	return etag
}

// etagMatch checks if the If-None-Match header matches the given tag.
// Implements weak comparison per RFC 7232 Section 2.3.2.
func etagMatch(inm, tag string) bool {
	tagOpaque := opaqueTag(tag)

	if inm == "*" {
		return true
	}

	for len(inm) > 0 {
		// Skip whitespace.
		for len(inm) > 0 && inm[0] == ' ' {
			inm = inm[1:]
		}
		if len(inm) == 0 {
			break
		}

		var candidate string
		if inm[0] == '"' {
			end := 1
			for end < len(inm) && inm[end] != '"' {
				end++
			}
			if end < len(inm) {
				candidate = inm[:end+1]
				inm = inm[end+1:]
			} else {
				candidate = inm
				inm = ""
			}
		} else if len(inm) >= 2 && inm[0] == 'W' && inm[1] == '/' {
			if len(inm) >= 3 && inm[2] == '"' {
				end := 3
				for end < len(inm) && inm[end] != '"' {
					end++
				}
				if end < len(inm) {
					candidate = inm[:end+1]
					inm = inm[end+1:]
				} else {
					candidate = inm
					inm = ""
				}
			} else {
				break
			}
		} else {
			end := 0
			for end < len(inm) && inm[end] != ',' {
				end++
			}
			candidate = inm[:end]
			inm = inm[end:]
		}

		if opaqueTag(candidate) == tagOpaque {
			return true
		}

		// Skip comma and whitespace.
		for len(inm) > 0 && (inm[0] == ',' || inm[0] == ' ') {
			inm = inm[1:]
		}
	}

	return false
}
