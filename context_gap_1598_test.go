package celeris

// celeris#1598 (i) and (ii): a goroutine keeps the Context past its handler
// (no Detach) and calls a response method in the gap, after the release and
// before the next request on the connection is handed the same Context (HTTP/1
// caches one Context per connection). The call must return, not panic on the
// stream the release cleared, and the next request must not inherit anything:
// it is answered with its own response, with only its own headers.

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/goceleris/celeris/internal/protocol/h2/stream"
)

// gapMethod is one exported response method called in the gap. call returns
// what the method returned (nil for a method with no error result).
type gapMethod struct {
	name string
	call func(c *Context) error
	// wantErr: the method has an error result and must return an error in the
	// gap (it would otherwise have written a response).
	wantErr bool
}

func gapMethods(t *testing.T) []gapMethod {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("late file"), 0o600); err != nil {
		t.Fatal(err)
	}
	fsys := fstest.MapFS{"f.txt": {Data: []byte("late file")}}
	tag := "@@LATE@@"
	return []gapMethod{
		{"Blob", func(c *Context) error { return c.Blob(200, "text/plain", []byte(tag)) }, true},
		{"String", func(c *Context) error { return c.String(200, "%s", tag) }, true},
		{"JSON", func(c *Context) error { return c.JSON(200, map[string]string{"k": tag}) }, true},
		{"XML", func(c *Context) error { return c.XML(200, gapXML{tag}) }, true},
		{"HTML", func(c *Context) error { return c.HTML(200, tag) }, true},
		{"NoContent", func(c *Context) error { return c.NoContent(204) }, true},
		{"Redirect", func(c *Context) error { return c.Redirect(302, "/"+tag) }, true},
		{"Status+StatusString", func(c *Context) error { return c.Status(418).StatusString(tag) }, true},
		{"StatusJSON", func(c *Context) error { return c.StatusJSON(map[string]string{"k": tag}) }, true},
		{"StatusXML", func(c *Context) error { return c.StatusXML(gapXML{tag}) }, true},
		{"StatusBlob", func(c *Context) error { return c.StatusBlob("text/plain", []byte(tag)) }, true},
		{"StreamReader", func(c *Context) error { return c.StreamReader(200, "text/plain", strings.NewReader(tag)) }, true},
		{"Respond", func(c *Context) error { return c.Respond(200, map[string]string{"k": tag}) }, true},
		{"AbortWithStatus", func(c *Context) error { return c.AbortWithStatus(403) }, true},
		{"FlushResponse", func(c *Context) error { return c.FlushResponse() }, true},
		{"Hijack", func(c *Context) error { _, err := c.Hijack(); return err }, true},
		{"File", func(c *Context) error { return c.File(filepath.Join(dir, "f.txt")) }, true},
		{"FileFromDir", func(c *Context) error { return c.FileFromDir(dir, "f.txt") }, true},
		{"FileFromFS", func(c *Context) error { return c.FileFromFS("f.txt", fsys) }, true},
		{"StreamWriter+Write", func(c *Context) error {
			sw := c.StreamWriter()
			if sw == nil {
				return errors.New("nil StreamWriter")
			}
			if err := sw.WriteHeader(200, [][2]string{{"x-late", tag}}); err == nil {
				return errors.New("WriteHeader returned nil")
			}
			_, err := sw.Write([]byte(tag))
			return err
		}, true},
		{"Status", func(c *Context) error { c.Status(418); return nil }, false},
		{"SetHeader", func(c *Context) error { c.SetHeader("x-late", tag); return nil }, false},
		{"SetHeaderTrust", func(c *Context) error { c.SetHeaderTrust("x-late", tag); return nil }, false},
		{"AppendRespHeader", func(c *Context) error { c.AppendRespHeader("x-late", tag); return nil }, false},
		{"AddHeader", func(c *Context) error { c.AddHeader("x-late", tag); return nil }, false},
		{"SetResponseHeaders", func(c *Context) error { c.SetResponseHeaders([][2]string{{"x-late", tag}}); return nil }, false},
		{"SetCookie", func(c *Context) error { c.SetCookie(&Cookie{Name: "late", Value: tag}); return nil }, false},
		{"DeleteCookie", func(c *Context) error { c.DeleteCookie("late", "/"); return nil }, false},
		{"Attachment", func(c *Context) error { c.Attachment(tag); return nil }, false},
		{"Inline", func(c *Context) error { c.Inline(tag); return nil }, false},
		{"Abort", func(c *Context) error { c.Abort(); return nil }, false},
		{"BufferResponse", func(c *Context) error { c.BufferResponse(); return nil }, false},
		{"CaptureResponse", func(c *Context) error { c.CaptureResponse(); return nil }, false},
		{"DiscardBufferedResponse", func(c *Context) error { c.DiscardBufferedResponse(); return nil }, false},
		{"SetResponseBody", func(c *Context) error { c.SetResponseBody([]byte(tag)); return nil }, false},
		{"OnRelease", func(c *Context) error { c.OnRelease(func() {}); return nil }, false},
	}
}

// gapXML is a body XML can encode.
type gapXML struct{ K string }

func newGapStream(rw stream.ResponseWriter) *stream.Stream {
	s := stream.NewH1Stream(1)
	s.Method, s.Path = "GET", "/r"
	s.ResponseWriter = rw
	return s
}

func TestReleasedContextRefusesAResponseInTheGap1598(t *testing.T) {
	for _, m := range gapMethods(t) {
		t.Run(m.name, func(t *testing.T) {
			rw := &mockResponseWriter{}
			s := newGapStream(rw)
			defer s.Release()
			c := acquireContext(s)
			if err := c.Blob(200, "text/plain", []byte("r1-body")); err != nil {
				t.Fatal(err)
			}
			releaseContext(c)

			// The gap: the kept Context, released, not yet handed over.
			rw.status, rw.headers, rw.body = 0, nil, nil
			var err error
			var panicked any
			func() {
				defer func() { panicked = recover() }()
				err = m.call(c)
			}()
			t.Logf("GAP %s: err=%v panic=%v", m.name, err, panicked)
			if panicked != nil {
				t.Fatalf("%s in the gap panicked: %v", m.name, panicked)
			}
			if m.wantErr && err == nil {
				t.Fatalf("%s in the gap returned nil, want an error", m.name)
			}
			if rw.status != 0 || rw.body != nil {
				t.Fatalf("%s in the gap wrote a response: %d %q", m.name, rw.status, rw.body)
			}

			// The next request on the connection gets the same Context, and
			// nothing of the gap call.
			c2 := acquireContext(s)
			if c2 != c {
				t.Fatal("the H1 stream did not hand back its cached Context")
			}
			if c2.written || c2.aborted || c2.bytesWritten != 0 || len(c2.respHeaders) != 0 ||
				c2.statusCode != 200 || c2.index != -1 || c2.extended || c2.bufferDepth != 0 ||
				c2.captureBody || c2.buffered || c2.streamWriter != nil || len(c2.onRelease) != 0 {
				t.Fatalf("the next request inherited state: written=%v aborted=%v bytes=%d headers=%q status=%d index=%d extended=%v bufferDepth=%d capture=%v buffered=%v onRelease=%d",
					c2.written, c2.aborted, c2.bytesWritten, c2.respHeaders, c2.statusCode, c2.index, c2.extended,
					c2.bufferDepth, c2.captureBody, c2.buffered, len(c2.onRelease))
			}
			if err := c2.Blob(200, "text/plain", []byte("r2-body")); err != nil {
				t.Fatalf("the next request's own Blob: %v", err)
			}
			want := [][2]string{{"content-type", "text/plain"}, {"content-length", "7"}}
			if rw.status != 200 || !bytes.Equal(rw.body, []byte("r2-body")) || fmt.Sprint(rw.headers) != fmt.Sprint(want) {
				t.Fatalf("the next request's response: %d %q %q, want 200 %q %q", rw.status, rw.headers, rw.body, want, "r2-body")
			}
			releaseContext(c2)
		})
	}
}

// Nothing between the release and the next acquire reads written as "a
// response was sent": the onRelease hooks run inside reset, before the
// release marks the Context, and see the request's own value.
func TestReleaseHooksSeeTheRequestsOwnWritten1598(t *testing.T) {
	for _, answer := range []bool{false, true} {
		rw := &mockResponseWriter{}
		s := newGapStream(rw)
		c := acquireContext(s)
		var seen []bool
		c.OnRelease(func() { seen = append(seen, c.IsWritten()) })
		if answer {
			_ = c.Blob(200, "text/plain", []byte("x"))
		}
		releaseContext(c)
		if len(seen) != 1 || seen[0] != answer {
			t.Fatalf("answered=%v: the onRelease hook saw IsWritten %v", answer, seen)
		}
		if !c.written {
			t.Fatal("a released Context does not read as written")
		}
		// The second release, on the connection's close, keeps it so.
		releaseContext(c)
		if !c.written {
			t.Fatal("a Context released twice does not read as written")
		}
		s.Release()
	}
}
