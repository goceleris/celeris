// Copyright 2009 The Go Authors.
//
// The handler below is derived from golang.org/x/net/http2/h2c (copyright 2018
// The Go Authors); that module is licensed as follows.
//
// Redistribution and use in source and binary forms, with or without
// modification, are permitted provided that the following conditions are
// met:
//
//    * Redistributions of source code must retain the above copyright
// notice, this list of conditions and the following disclaimer.
//    * Redistributions in binary form must reproduce the above
// copyright notice, this list of conditions and the following disclaimer
// in the documentation and/or other materials provided with the
// distribution.
//    * Neither the name of Google LLC nor the names of its
// contributors may be used to endorse or promote products derived from
// this software without specific prior written permission.
//
// THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS
// "AS IS" AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT
// LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR
// A PARTICULAR PURPOSE ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT
// OWNER OR CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL,
// SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT
// LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
// DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
// THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
// (INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
// OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.

package std

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/textproto"
	"strings"

	"golang.org/x/net/http/httpguts"
	"golang.org/x/net/http2"

	"github.com/goceleris/celeris/internal/protocol/h1"
)

// h2cHandler is the std engine's h2c front end: it intercepts the two ways an
// HTTP/2 connection begins on a cleartext HTTP/1 listener (RFC 7540 3.4, prior
// knowledge, and 3.2, the Upgrade handshake), hijacks the connection and
// serves it through h2s.ServeConn, and passes every other request on to next.
// Each way is switched on by its own field (priorKnowledge, upgrade), so one
// handler serves every combination Config.Protocol and Config.EnableH2Upgrade
// resolve to (engine.go says which): a way that is off is not intercepted, and
// its request goes to next as the plain HTTP/1.1 request it also is.
//
// It is golang.org/x/net/http2/h2c's handler (Copyright 2018 The Go
// Authors, BSD-3-Clause), with one difference, which is why it is not that
// package's: on go1.27 it calls ServeConn with no BaseConfig (celeris#878;
// h2cBaseConfig says what the other builds pass). h2c passes
// the http.Server the request came in on, and x/net then serves the
// connection through a one-off http.Server built for it alone (go1.27 and
// later, where x/net/http2 wraps net/http's HTTP/2 server; server_wrap.go),
// which nothing can ever shut down. With no BaseConfig the connection is
// served through the server h2s was registered with (http2.ConfigureServer in
// New), and http.Server.Shutdown reaches it: net/http stops tracking a hijacked
// connection, but the GOAWAY hook registered on that server still does.
// The connection is thereby served under the engine's own Config limits
// (ReadTimeout, WriteTimeout, MaxHeaderBytes) and, since h2s.IdleTimeout is
// copied from the server by ConfigureServer, IdleTimeout, which an h2c
// connection used to be exempt from. Prior-knowledge detection and the 500 on
// a failed upgrade are unchanged; the upgrade test takes h2c as the sole
// token of Upgrade (isH2CUpgrade, celeris#889). The body of an upgrade request is read as before,
// into memory before the connection is taken over, but no further than
// MaxRequestBodySize (celeris#976), and a declared Content-Length over it is
// refused before any of the body is read.
type h2cHandler struct {
	next http.Handler
	h2s  *http2.Server //nolint:staticcheck // SA1019: the type ServeConn is a method of; see the import comment in engine.go.
	// priorKnowledge: serve a connection that opens with the HTTP/2 preface
	// (RFC 7540 3.4). Off on Protocol HTTP1, which has no prior-knowledge
	// h2c.
	priorKnowledge bool
	// upgrade: honour a request for the RFC 7540 3.2 upgrade
	// (Config.EnableH2Upgrade, as resolved). Off, such a request is served
	// as plain HTTP/1.1 with its headers untouched.
	upgrade bool
	// maxBody is Config.MaxRequestBodySize, which bounds the body of an
	// upgrade request as it bounds every other (celeris#976); 0 = unlimited.
	maxBody int64
	// wrap puts the connection's slot of Config.MaxConns on a connection this
	// handler hijacks (Engine.wrapHijacked); nil is the identity.
	wrapHijack func(net.Conn) net.Conn
	// bodyRefused counts an upgrade request refused for its body as Bridge
	// counts a body it refuses: a request and a request-body error (may be
	// nil).
	bodyRefused func()
}

func (h *h2cHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Prior knowledge (RFC 7540 3.4).
	if h.priorKnowledge && r.Method == "PRI" && len(r.Header) == 0 && r.URL.Path == "*" && r.Proto == "HTTP/2.0" {
		conn, err := h2cPriorKnowledge(w, h.wrap)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		h.h2s.ServeConn(conn, &http2.ServeConnOpts{ //nolint:staticcheck // SA1019: see the import comment in engine.go.
			Context:          r.Context(),
			Handler:          h.next,
			BaseConfig:       h2cBaseConfig(r),
			SawClientPreface: true,
		})
		return
	}
	// Upgrade to h2c (RFC 7540 3.2). Its HTTP2-Settings header is judged
	// first, by the rule every engine applies (h2cSettings): a request
	// without exactly one that decodes is not upgraded, and goes on to next
	// as the HTTP/1.1 request it also is, body unread and the limits that
	// apply to every request body applying to it (RFC 7540 3.2.1: a server
	// MUST NOT upgrade then; it did answer 500).
	if h.upgrade && isH2CUpgrade(r.Header) {
		if settings, ok := h2cSettings(r.Header); ok {
			h.serveUpgrade(w, r, settings)
			return
		}
	}
	h.next.ServeHTTP(w, r)
}

// serveUpgrade answers an Upgrade: h2c request that has passed the tests of
// ServeHTTP with 101 and serves the connection as HTTP/2, the request as its
// stream 1.
func (h *h2cHandler) serveUpgrade(w http.ResponseWriter, r *http.Request, settings []byte) {
	conn, err := h2cUpgrade(w, r, h.maxBody, h.wrap)
	if err != nil {
		if errors.Is(err, errH2CUpgradeBodyTooLarge) {
			// The connection is not taken over: refuse as Bridge does
			// a body over the limit (celeris#976). Close it after the
			// answer, as the rest of the body is unread.
			if h.bodyRefused != nil {
				h.bodyRefused()
			}
			closeAfterUnreadBody(w)
			http.Error(w, "request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	defer func() { _ = conn.Close() }()
	// The upgrade request is stream 1 but keeps its HTTP/1 context, which
	// the stream's RST_STREAM does not cancel; give it one that the
	// watcher cancels when the client resets stream 1 (celeris#949).
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	conn = newH2CStream1Watch(conn, cancel)
	// x/net's legacy server (-tags http2legacy) passes the upgrade request
	// on as the HTTP/1 request it came in as, so it is marked HTTP/2 here:
	// the bridge then serves it on an HTTP/2 stream (c.Protocol() "2", the
	// drain gate, the stream's cancel). net/http's go1.27 server rebuilds
	// it as HTTP/2 itself, so that build is unchanged (celeris#949).
	ur := r.WithContext(ctx)
	ur.Proto, ur.ProtoMajor, ur.ProtoMinor = "HTTP/2.0", 2, 0
	h.h2s.ServeConn(conn, &http2.ServeConnOpts{ //nolint:staticcheck // SA1019: see the import comment in engine.go.
		Context:        r.Context(),
		Handler:        h.next,
		BaseConfig:     h2cBaseConfig(r),
		UpgradeRequest: ur,
		Settings:       settings,
	})
}

// wrap applies wrapHijack.
func (h *h2cHandler) wrap(c net.Conn) net.Conn {
	if h.wrapHijack == nil {
		return c
	}
	return h.wrapHijack(c)
}

// h2cPriorKnowledge hijacks the connection and checks the rest of the client
// preface, the part of it net/http read as the request "PRI * HTTP/2.0"; the
// returned conn gives ServeConn that part back, as it expects it first.
func h2cPriorKnowledge(w http.ResponseWriter, wrap func(net.Conn) net.Conn) (net.Conn, error) {
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, err
	}
	conn = wrap(conn)
	const expectedBody = "SM\r\n\r\n"
	buf := make([]byte, len(expectedBody))
	n, err := io.ReadFull(rw, buf)
	if err != nil {
		// The connection is ours since the hijack: close it, which also gives its
		// slot of Config.MaxConns back (left open, it would hold the slot until
		// the garbage collector found it).
		_ = conn.Close()
		return nil, fmt.Errorf("h2c: error reading client preface: %w", err)
	}
	if string(buf[:n]) == expectedBody {
		return newH2CBufConn(conn, rw), nil
	}
	_ = conn.Close()
	return nil, errors.New("h2c: invalid client preface")
}

// errH2CUpgradeBodyTooLarge is h2cUpgrade's error for an upgrade request whose
// body is over Config.MaxRequestBodySize.
var errH2CUpgradeBodyTooLarge = errors.New("h2c: upgrade request body over MaxRequestBodySize")

// h2cUpgrade answers an HTTP/1.1 upgrade request with 101 and hijacks the
// connection (RFC 7540 3.2); its HTTP2-Settings header has been judged
// (h2cSettings). maxBody is the largest request body it buffers (0 = no
// limit): a larger one is errH2CUpgradeBodyTooLarge, with the connection not
// taken over (celeris#976), and a declared Content-Length over it is that
// error before a byte is read.
func h2cUpgrade(w http.ResponseWriter, r *http.Request, maxBody int64, wrap func(net.Conn) net.Conn) (_ net.Conn, err error) {
	// A declared Content-Length over the limit is refused before a byte of
	// the body is read: the client may never send it, and the read below
	// would wait for the bytes (or for ReadTimeout). No length declared (-1,
	// chunked) keeps the read, which stops one byte past the limit.
	if maxBody > 0 && r.ContentLength > maxBody {
		return nil, errH2CUpgradeBodyTooLarge
	}
	// The request is served as stream 1, body included: read it before the
	// connection is taken over, but no further than the limit that applies
	// to every request body (Bridge.ServeHTTP reads the same way: one byte
	// past the limit tells "over" from "exactly at"). It used to read all of
	// it, so a client could make the server buffer a body of any size
	// before MaxRequestBodySize was looked at (celeris#976).
	var body []byte
	if maxBody > 0 {
		limit := maxBody
		if limit < math.MaxInt64 { // maxBody+1 wraps for MaxInt64
			limit++
		}
		body, err = io.ReadAll(io.LimitReader(r.Body, limit))
		if err == nil && int64(len(body)) > maxBody {
			return nil, errH2CUpgradeBodyTooLarge
		}
	} else {
		body, err = io.ReadAll(r.Body)
	}
	if err != nil {
		return nil, err
	}
	r.Body = io.NopCloser(bytes.NewBuffer(body))

	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, err
	}
	conn = wrap(conn)
	_, _ = rw.Write([]byte("HTTP/1.1 101 Switching Protocols\r\n" +
		"Connection: Upgrade\r\n" +
		"Upgrade: h2c\r\n\r\n"))
	return newH2CBufConn(conn, rw), nil
}

// isH2CUpgrade reports whether the headers properly request an upgrade to h2c
// (RFC 7540 3.2): every Upgrade line is exactly the one token h2c, and the
// Connection header lists both Upgrade and HTTP2-Settings. A request whose
// Connection lacks either token is not one: a proxy that does not see
// "Connection: Upgrade" treats the request as an ordinary one, and switching
// protocols behind its back is the h2c smuggling shape. A request that offers other
// protocols as well ("Upgrade: websocket, h2c", a second Upgrade line) is not
// one, as on epoll, io_uring and adaptive (SECURITY.md, "H2C upgrade
// single-token Upgrade enforcement"): x/net's test, which this was, takes any
// list that contains h2c, and picks h2c for a client that asked for a choice
// among protocols (celeris#889).
func isH2CUpgrade(h http.Header) bool {
	up := h[textproto.CanonicalMIMEHeaderKey("Upgrade")]
	if len(up) == 0 {
		return false
	}
	for _, v := range up {
		if !strings.EqualFold(strings.TrimSpace(v), "h2c") {
			return false
		}
	}
	conn := h[textproto.CanonicalMIMEHeaderKey("Connection")]
	return httpguts.HeaderValuesContainsToken(conn, "Upgrade") &&
		httpguts.HeaderValuesContainsToken(conn, "HTTP2-Settings")
}

// h2cSettings applies the one rule every engine applies to the HTTP2-Settings
// header field of an Upgrade: h2c request (RFC 7540 3.2.1), and returns the
// SETTINGS payload it carries: the request upgrades only if there is exactly
// one such field and its value decodes (h1.DecodeHTTP2Settings; an empty value
// is a valid empty payload). If not, ok is false: a server MUST NOT upgrade
// when the field is missing or repeated, and the request is served as the
// HTTP/1.1 request it also is, as on epoll, io_uring and adaptive, not refused.
// Only SP and HTAB are trimmed, as on the native engines (net/http has done it).
func h2cSettings(h http.Header) (settings []byte, ok bool) {
	vals := h[textproto.CanonicalMIMEHeaderKey("HTTP2-Settings")]
	if len(vals) != 1 {
		return nil, false
	}
	settings, err := h1.DecodeHTTP2Settings(strings.Trim(vals[0], " \t"))
	return settings, err == nil
}

// newH2CBufConn flushes rw and returns conn, or, if net/http's reader holds
// bytes it has read ahead, a conn whose reads drain them first.
func newH2CBufConn(conn net.Conn, rw *bufio.ReadWriter) net.Conn {
	_ = rw.Flush()
	if rw.Reader.Buffered() == 0 {
		return conn
	}
	return &h2cBufConn{Conn: conn, Reader: rw.Reader}
}

// h2cBufConn wraps a net.Conn, but reads drain the bufio.Reader first.
type h2cBufConn struct {
	net.Conn
	*bufio.Reader
}

func (c *h2cBufConn) Read(p []byte) (int, error) {
	if c.Reader == nil {
		return c.Conn.Read(p)
	}
	n := c.Buffered()
	if n == 0 {
		c.Reader = nil
		return c.Conn.Read(p)
	}
	if n < len(p) {
		p = p[:n]
	}
	return c.Reader.Read(p)
}
