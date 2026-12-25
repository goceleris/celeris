package celeris

import (
	"strings"
	"testing"
)

// celeris#1770: no implicit head goes onto an upgraded (WebSocket) connection, onto
// a response written whole, or onto one that is not the writer's; a writer on a
// fresh request still sends it. Engine-free: a recording Streamer.
func TestImplicitHeadGuard1770(t *testing.T) {
	cases := []struct {
		name string
		run  func(t *testing.T, c *Context) *StreamWriter
		want string
	}{
		{"fresh-request", func(t *testing.T, c *Context) *StreamWriter { return c.StreamWriter() }, "WriteHeader 200|Write x|Flush"},
		{"writer-before-upgrade", func(t *testing.T, c *Context) *StreamWriter {
			sw := c.StreamWriter()
			if !c.UpgradeWebSocket(func([]byte) {}) {
				t.Fatal("UpgradeWebSocket refused")
			}
			return sw
		}, "Write x|Flush"},
		{"writer-after-upgrade", func(t *testing.T, c *Context) *StreamWriter {
			if !c.UpgradeWebSocket(func([]byte) {}) {
				t.Fatal("UpgradeWebSocket refused")
			}
			return c.StreamWriter()
		}, "Write x|Flush"},
		{"writer-after-whole-response", func(t *testing.T, c *Context) *StreamWriter {
			if err := c.String(200, "whole"); err != nil {
				t.Fatal(err)
			}
			return c.StreamWriter()
		}, ""}, // born closed (celeris#1766): nothing reaches the engine
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recordingStreamer835{}
			s := newKeptStream(rec)
			s.OnWSUpgrade = func(func([]byte)) {}
			defer s.Release()
			c := acquireContext(s)
			sw := tc.run(t, c)
			if sw == nil {
				t.Fatal("no StreamWriter")
			}
			rec.streamed = nil // only what the first Write and Flush send
			if _, err := sw.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
			if err := sw.Flush(); err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(rec.streamed, "|"); got != tc.want {
				t.Errorf("sent %q, want %q", got, tc.want)
			}
			releaseContext(c)
		})
	}
}
