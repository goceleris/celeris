package celeris_test

// A response has one Content-Length however the handler spelt the name (Context.SetResponseHeaders). These tests read the response on
// the wire, on every engine.

import (
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

type framingWire struct {
	dateCase
	// length is the one Content-Length the response must have; body, that of
	// the body that must follow the head.
	length, body int
	ctype        string // "" : not asked
	// native: net/http sends a declared length with no body for this one.
	native bool
}

func framingCases(t *testing.T) []framingWire {
	const largeSize = 96 << 10
	dir := t.TempDir()
	small, large := filepath.Join(dir, "small.txt"), filepath.Join(dir, "large.txt")
	if err := os.WriteFile(small, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Over the size from which the epoll engine sends a file with sendfile.
	if err := os.WriteFile(large, bytes.Repeat([]byte("a"), largeSize), 0o600); err != nil {
		t.Fatal(err)
	}
	set := func(write celeris.HandlerFunc, name, value string) celeris.HandlerFunc {
		return func(c *celeris.Context) error {
			c.SetResponseHeaders([][2]string{{name, value}})
			return write(c)
		}
	}
	blob := func(c *celeris.Context) error { return c.Blob(200, "text/plain", []byte("ok")) }
	str := func(c *celeris.Context) error { return c.String(200, "ok") }
	none := func(c *celeris.Context) error { return c.NoContent(200) }
	buffered := func(name, value string) celeris.HandlerFunc {
		return func(c *celeris.Context) error {
			c.BufferResponse()
			if err := set(blob, name, value)(c); err != nil {
				return err
			}
			return c.FlushResponse()
		}
	}
	file := func(path string) celeris.HandlerFunc {
		return func(c *celeris.Context) error { return c.File(path) }
	}
	var out []framingWire
	add := func(name, method string, h celeris.HandlerFunc, length, body int, ctype string, native bool) {
		out = append(out, framingWire{dateCase{name: name, method: method, h: h}, length, body, ctype, native})
	}
	for _, v := range []struct {
		label, value, large string
		n                   int
	}{{"same", "2", strconv.Itoa(largeSize), 2}, {"different", "9", "99999", 9}} {
		const cl = "Content-Length"
		add("length-blob-"+v.label, "GET", set(blob, cl, v.value), 2, 2, "", false)
		add("length-string-"+v.label, "GET", set(str, cl, v.value), 2, 2, "", false)
		add("length-buffered-"+v.label, "GET", buffered(cl, v.value), 2, 2, "", false)
		add("length-file-"+v.label, "GET", set(file(small), cl, v.value), 2, 2, "", false)
		add("length-largefile-"+v.label, "GET", set(file(large), cl, v.large), largeSize, largeSize, "", false)
		add("length-headfile-"+v.label, "HEAD", set(file(small), cl, v.value), 2, 0, "", false)
		add("length-headlargefile-"+v.label, "HEAD", set(file(large), cl, v.large), largeSize, 0, "", false)
		add("length-none-"+v.label, "GET", set(none, cl, v.value), 0, 0, "", true)
		// A HEAD with no body keeps the declared length.
		add("length-headnone-"+v.label, "HEAD", set(none, cl, v.value), v.n, 0, "", false)
	}
	return out
}

func checkFraming(t *testing.T, addr string, c framingWire) {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, c.method+" /"+c.name+" HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("read: %v after %q", err, raw[:min(len(raw), 300)])
	}
	head, body, ok := strings.Cut(string(raw), "\r\n\r\n")
	if !ok {
		t.Fatalf("no response head: %q", raw[:min(len(raw), 300)])
	}
	var lengths, types []string
	for _, line := range strings.Split(head, "\r\n")[1:] {
		name, value, _ := strings.Cut(line, ": ")
		switch {
		case strings.EqualFold(name, "content-length"):
			lengths = append(lengths, value)
		case strings.EqualFold(name, "content-type"):
			types = append(types, value)
		}
	}
	if !slices.Equal(lengths, []string{strconv.Itoa(c.length)}) {
		t.Errorf("Content-Length %q, want %d alone", lengths, c.length)
	}
	if c.ctype != "" && !slices.Equal(types, []string{c.ctype}) {
		t.Errorf("Content-Type %q, want %q alone", types, c.ctype)
	}
	if len(body) != c.body {
		t.Errorf("body %d bytes, want %d", len(body), c.body)
	}
}

func TestFramingNamesInAnyCase(t *testing.T) {
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll, celeris.IOUring, celeris.Adaptive)
	}
	cases := framingCases(t)
	routes := make([]dateCase, len(cases))
	for i, c := range cases {
		routes[i] = c.dateCase
		if c.method != "HEAD" {
			routes[i].method = ""
		}
	}
	for _, eng := range engines {
		t.Run(eng.String(), func(t *testing.T) {
			addr := startDate(t, eng, celeris.HTTP1, routes)
			for _, c := range cases {
				if c.native && eng == celeris.Std {
					continue
				}
				t.Run(c.name, func(t *testing.T) { checkFraming(t, addr, c) })
			}
		})
	}
}
