// Package errheader prepares the response headers for an error answer that a
// shipped middleware writes itself.
package errheader

import (
	"slices"
	"strings"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/ctxkit"
)

// Drop removes content-type and content-length from the response headers set on
// c (celeris#1811): they describe the response the handler meant to send, not
// the answer the middleware is about to write in its place. Where no answer can
// follow (a detached Context, whose headers belong to its goroutine, or one
// already answered), it does not touch them.
func Drop(c *celeris.Context) {
	if !ctxkit.Answerable(c) {
		return
	}
	hs := c.ResponseHeaders()
	if slices.ContainsFunc(hs, describesBody) {
		c.SetResponseHeaders(slices.DeleteFunc(slices.Clone(hs), describesBody))
	}
}

func describesBody(h [2]string) bool {
	return strings.EqualFold(h[0], "content-type") || strings.EqualFold(h[0], "content-length")
}
