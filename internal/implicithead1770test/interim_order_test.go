package implicithead1770test

import (
	"errors"
	"testing"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris"
)

// celeris#1770: a handler that sent only an interim (1xx) head with its
// StreamWriter is owed the final head. On a route that is not Async the handler
// runs on the event loop, where a whole response is written straight to the
// connection while the 103 still waits in the write queue: the final head went
// out first, and the 103 on a closed stream. The frames are asserted in wire
// order, on the inline and the Async route.

func interimHandler1770(c *celeris.Context) error {
	sw := c.StreamWriter()
	if err := sw.WriteHeader(103, [][2]string{{"link", "</a.css>; rel=preload"}}); err != nil {
		return err
	}
	switch c.Param("kind") {
	case "flush":
		return sw.Flush()
	case "close":
		return sw.Close()
	case "error":
		return errors.New("late1770")
	}
	return nil
}

func TestInterimThenFinalHeadOrder1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		if cell.engine == celeris.Std {
			continue // net/http writes its own frames
		}
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, func(s *celeris.Server, _ *rec1770) {
				s.GET("/inline/:kind", interimHandler1770)
				s.GET("/pool/:kind", interimHandler1770).Async()
				s.GET("/next", func(c *celeris.Context) error { return c.String(200, markNext1770) })
			})
			for _, route := range []string{"inline", "pool"} {
				for _, kind := range []string{"return", "flush", "close", "error"} {
					t.Run(route+"/"+kind, func(t *testing.T) {
						c := dialH2(t, srv.addr)
						c.get(1, "/"+route+"/"+kind)
						if !c.waitEnded(1, readTimeout1770) {
							t.Fatalf("stream 1 did not end: %s; %s", describe1770(c.stream(1)), c.connIssues())
						}
						c.get(3, "/next")
						if !c.settle(3) {
							t.Errorf("the next stream on the connection did not answer: %s", c.connIssues())
						}
						fs := c.stream(1)
						wire := describe1770(fs)
						t.Logf("INTERIM1770 %s/%s/%s: %s", cell.name, route, kind, wire)
						if issues := c.connIssues(); issues != "" {
							t.Errorf("connection: %s", issues)
						}
						if len(fs) < 2 || fs[0].typ != http2.FrameHeaders || fs[0].status != "103" || fs[0].endStream() {
							t.Fatalf("the 103 is not the first frame of the stream: %s", wire)
						}
						// Nothing follows the frame that ends the stream.
						for i, f := range fs[:len(fs)-1] {
							if f.endStream() || f.typ == http2.FrameRSTStream {
								t.Errorf("frame %d ends the stream and more follow: %s", i, wire)
							}
						}
						switch last := fs[len(fs)-1]; kind {
						case "error":
							if last.typ != http2.FrameRSTStream {
								t.Errorf("a handler error after a 103 does not reset the stream: %s", wire)
							}
						case "flush", "close":
							// The writer's own final head, with the Context's
							// headers (TestInterimIsNotTheFinalHead1770).
							if fs[1].typ != http2.FrameHeaders || fs[1].status != "200" || !last.endStream() {
								t.Errorf("want 103, then the final 200, then the end of the stream: %s", wire)
							}
						default:
							if fs[1].typ != http2.FrameHeaders || fs[1].status != "200" || fs[1].fields["content-length"] != "0" || !last.endStream() {
								t.Errorf("want 103, then the final 200 with content-length 0, then the end of the stream: %s", wire)
							}
						}
					})
				}
			}
		})
	}
}
