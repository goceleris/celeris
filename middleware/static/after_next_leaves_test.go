package static_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/static"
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

// TestStaticHeadersOnFileResponse: the file is the response, written by the
// middleware itself with its validators and Cache-Control already set, so the
// client has them in the headers, and the next handler is not reached for a
// file that exists. A name that is not a file falls through to the next handler.
func TestStaticHeadersOnFileResponse(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("file body"), 0o644); err != nil {
		t.Fatal(err)
	}
	base := startAfterNextServer(t, func(s *celeris.Server) {
		s.Use(static.New(static.Config{Root: root, MaxAge: time.Hour}))
		s.GET("/*p", func(c *celeris.Context) error { return c.String(200, "next") })
	})
	resp, err := http.Get(base + "/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(b) != "file body" {
		t.Fatalf("body %q", b)
	}
	etag, lm, cc := resp.Header.Get("Etag"), resp.Header.Get("Last-Modified"), resp.Header.Get("Cache-Control")
	if etag == "" || lm == "" || cc != "public, max-age=3600" {
		t.Fatalf("headers on the file response: etag %q last-modified %q cache-control %q", etag, lm, cc)
	}
	req, _ := http.NewRequest("GET", base+"/a.txt", nil)
	req.Header.Set("If-None-Match", etag)
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 304 {
		t.Errorf("If-None-Match: status %d, want 304", resp.StatusCode)
	}
	resp, err = http.Get(base + "/missing.txt")
	if err != nil {
		t.Fatal(err)
	}
	b, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if string(b) != "next" {
		t.Errorf("a name that is not a file: body %q, want the next handler's", b)
	}
}
