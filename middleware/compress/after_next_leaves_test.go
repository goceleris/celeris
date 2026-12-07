package compress_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/compress"
)

func startAfterNextServer(t *testing.T, setup func(s *celeris.Server)) string {
	t.Helper()
	s := celeris.New(celeris.Config{Engine: celeris.Std})
	setup(s)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.StartWithListenerAndContext(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("server did not stop within 10s")
		}
	})
	return "http://" + ln.Addr().String()
}

// TestCompressHeadersOnResponseOfHandlerThatWritesAtOnce: the body is encoded
// and Content-Encoding and Vary are set before the response is sent, so the
// client has them in the headers of a response the handler wrote with c.String.
func TestCompressHeadersOnResponseOfHandlerThatWritesAtOnce(t *testing.T) {
	payload := strings.Repeat("compressible text ", 200)
	base := startAfterNextServer(t, func(s *celeris.Server) {
		s.Use(compress.New())
		s.GET("/v", func(c *celeris.Context) error { return c.String(200, "%s", payload) })
	})
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	req, _ := http.NewRequest("GET", base+"/v", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if got := resp.Header.Get("Content-Encoding"); got != "gzip" {
		t.Fatalf("Content-Encoding %q, want gzip", got)
	}
	if !strings.Contains(strings.ToLower(resp.Header.Get("Vary")), "accept-encoding") {
		t.Errorf("Vary %q does not name Accept-Encoding", resp.Header.Get("Vary"))
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("body is not gzip: %v", err)
	}
	plain, _ := io.ReadAll(zr)
	if string(plain) != payload {
		t.Errorf("decoded body differs: %d bytes, want %d", len(plain), len(payload))
	}
}
