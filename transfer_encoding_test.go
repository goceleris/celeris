package celeris_test

// The server frames a response itself: a response written whole, or a file, has
// its Content-Length, and a StreamWriter's body goes in its chunks. A
// handler that also set Transfer-Encoding, in any spelling, got both on epoll,
// io_uring and Adaptive, and its client could not read the body.

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

type codingCase struct {
	name, method string
	h            celeris.HandlerFunc
	// body the client must read; status 200 unless set.
	body   string
	status int
	// chunked: the writer frames this one in chunks itself.
	chunked bool
}

func codingCases(t *testing.T) []codingCase {
	const largeSize = 96 << 10
	dir := t.TempDir()
	small, large := filepath.Join(dir, "small.txt"), filepath.Join(dir, "large.txt")
	if err := os.WriteFile(small, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(large, bytes.Repeat([]byte("a"), largeSize), 0o600); err != nil {
		t.Fatal(err)
	}
	set := func(write celeris.HandlerFunc) celeris.HandlerFunc {
		return func(c *celeris.Context) error {
			c.SetHeader("Transfer-Encoding", "chunked")
			return write(c)
		}
	}
	given := func(name, value string, write celeris.HandlerFunc) celeris.HandlerFunc {
		return func(c *celeris.Context) error {
			c.SetResponseHeaders([][2]string{{name, value}})
			return write(c)
		}
	}
	str := func(c *celeris.Context) error { return c.String(200, "ok") }
	js := func(c *celeris.Context) error { return c.Blob(200, "application/json", []byte(`{"a":1}`)) }
	none := func(c *celeris.Context) error { return c.NoContent(200) }
	file := func(p string) celeris.HandlerFunc { return func(c *celeris.Context) error { return c.File(p) } }
	big := strings.Repeat("a", largeSize)
	// A StreamWriter head with the caller's own list.
	stream := func(status int, body string, fields ...[2]string) celeris.HandlerFunc {
		return func(c *celeris.Context) error {
			sw := c.StreamWriter()
			if err := sw.WriteHeader(status, fields); err != nil {
				return err
			}
			if body != "" {
				if _, err := sw.Write([]byte(body)); err != nil {
					return err
				}
			}
			return sw.Close()
		}
	}
	te := [2]string{"transfer-encoding", "chunked"}
	return []codingCase{
		{name: "stream", h: stream(200, "ok", te), body: "ok", chunked: true},
		{name: "streamcapital", h: stream(200, "ok", [2]string{"Transfer-Encoding", "chunked"}), body: "ok", chunked: true},
		{name: "streamupper", h: stream(200, "ok", [2]string{"TRANSFER-ENCODING", "gzip"}), body: "ok", chunked: true},
		{name: "streamdetached", h: func(c *celeris.Context) error {
			done := c.Detach()
			defer done()
			return stream(200, "ok", [2]string{"Transfer-Encoding", "chunked"})(c)
		}, body: "ok", chunked: true},
		{name: "streamhead", method: "HEAD", h: stream(200, "", [2]string{"Transfer-Encoding", "chunked"}), chunked: true},
		{name: "streamheadlength", method: "HEAD", h: stream(200, "", [2]string{"content-length", "5"}, [2]string{"Transfer-Encoding", "chunked"})},
		{name: "stream204", h: stream(204, "", [2]string{"Transfer-Encoding", "chunked"}), status: 204},
		{name: "string", h: set(str), body: "ok"},
		{name: "json", h: set(js), body: `{"a":1}`},
		{name: "given", h: given("Transfer-Encoding", "chunked", str), body: "ok"},
		{name: "upper", h: given("TRANSFER-ENCODING", "chunked", js), body: `{"a":1}`},
		{name: "lower", h: given("transfer-encoding", "chunked", str), body: "ok"},
		{name: "gzip", h: given("Transfer-Encoding", "gzip", str), body: "ok"},
		{name: "buffered", h: func(c *celeris.Context) error {
			c.BufferResponse()
			if err := set(str)(c); err != nil {
				return err
			}
			return c.FlushResponse()
		}, body: "ok"},
		{name: "twice", h: func(c *celeris.Context) error {
			c.AddHeader("transfer-encoding", "chunked")
			c.AddHeader("transfer-encoding", "chunked")
			return str(c)
		}, body: "ok"},
		{name: "file", h: set(file(small)), body: "ok"},
		{name: "largefile", h: set(file(large)), body: big},
		{name: "nocontent", h: set(none)},
		{name: "head", method: "HEAD", h: set(str)},
		{name: "headfile", method: "HEAD", h: set(file(small))},
		// A list of two that ends in content-length.
		{name: "headnone", method: "HEAD", h: given("Transfer-Encoding", "chunked", func(c *celeris.Context) error {
			c.AddHeader("content-length", "5")
			return c.NoContent(200)
		})},
		{name: "status404", h: set(func(c *celeris.Context) error { return c.String(404, "no") }), body: "no", status: 404},
		{name: "status204", h: set(func(c *celeris.Context) error { return c.NoContent(204) }), status: 204},
	}
}

func codingServer(t *testing.T, eng celeris.EngineType, cases []codingCase) string {
	t.Helper()
	routes := make([]dateCase, len(cases))
	for i, c := range cases {
		routes[i] = dateCase{name: c.name, method: c.method, h: c.h}
	}
	return startDate(t, eng, celeris.HTTP1, routes)
}

func codingEngines() []celeris.EngineType {
	if runtime.GOOS == "linux" {
		return []celeris.EngineType{celeris.Std, celeris.Epoll, celeris.IOUring, celeris.Adaptive}
	}
	return []celeris.EngineType{celeris.Std}
}

// The client of net/http reads every response whole, and on the same
// connection the next one.
func TestHandlerTransferEncodingIsNotSent(t *testing.T) {
	cases := codingCases(t)
	for _, eng := range codingEngines() {
		if eng == celeris.Std {
			continue // net/http frames these itself
		}
		t.Run(eng.String(), func(t *testing.T) {
			addr := codingServer(t, eng, cases)
			client := &http.Client{Timeout: 3 * time.Second}
			defer client.CloseIdleConnections()
			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					method, status := c.method, c.status
					if method == "" {
						method = "GET"
					}
					if status == 0 {
						status = 200
					}
					req, err := http.NewRequest(method, "http://"+addr+"/"+c.name, nil)
					if err != nil {
						t.Fatal(err)
					}
					for range 2 {
						resp, err := client.Do(req)
						if err != nil {
							t.Fatal(err)
						}
						body, err := io.ReadAll(resp.Body)
						_ = resp.Body.Close()
						if err != nil {
							t.Fatalf("read: %v", err)
						}
						if resp.StatusCode != status || string(body) != c.body {
							t.Fatalf("status %d, %d body bytes, want %d and %d", resp.StatusCode, len(body), status, len(c.body))
						}
						// net/http takes the field out of Header; for a HEAD it
						// still says what the head said.
						var want []string
						if c.chunked {
							want = []string{"chunked"}
						}
						if !slices.Equal(resp.TransferEncoding, want) || resp.Header.Get("Transfer-Encoding") != "" {
							t.Fatalf("transfer encoding %q %q, want %q", resp.TransferEncoding, resp.Header.Get("Transfer-Encoding"), want)
						}
					}
				})
			}
		})
	}
}
