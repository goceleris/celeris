package compress_test

import (
	"bufio"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/compress"
)

// celeris#1811: a handler declares the type and size of what it is about to
// send and compress encodes it. The response has one Content-Type, the
// handler's, and one Content-Length, that of the encoded body.
func TestOneContentTypeAndLength1811(t *testing.T) {
	const declaredType = "application/problem+json"
	s := celeris.New(celeris.Config{
		Engine: celeris.Std, Protocol: celeris.HTTP1, Addr: "127.0.0.1:0", ShutdownTimeout: 2 * time.Second,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	s.GET("/z", func(c *celeris.Context) error {
		c.SetHeader("Content-Type", declaredType)
		c.SetHeader("Content-Length", "4000")
		return c.Blob(200, "text/plain", []byte(strings.Repeat("a", 4000)))
	}).Use(compress.New())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithContext(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	for range 600 {
		if s.Addr() != nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	conn, err := net.Dial("tcp", s.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.WriteString(conn, "GET /z HTTP/1.1\r\nHost: x\r\nAccept-Encoding: gzip\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	res, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		// net/http refuses a response with two lengths that differ.
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatalf("body: %d bytes: %v", len(body), err)
	}
	if got := res.Header.Values("Content-Encoding"); len(got) != 1 || got[0] != "gzip" {
		t.Errorf("Content-Encoding %q, want gzip", got)
	}
	if got := res.Header.Values("Content-Type"); len(got) != 1 || got[0] != declaredType {
		t.Errorf("Content-Type %q, want one line, %s", got, declaredType)
	}
	if res.ContentLength != int64(len(body)) || len(body) >= 4000 {
		t.Errorf("Content-Length %d, body %d bytes", res.ContentLength, len(body))
	}
}
