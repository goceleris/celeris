//go:build linux && !race

package celeris_test

// celeris#1598 (i) and (ii) on the wire: a goroutine keeps request 1's Context
// past its handler (no Detach) and calls one response method in the gap, after
// the release and before request 2 is sent on the same connection. The call
// must return (an error where it has an error result), never panic, and
// request 2 and the GET /ping behind it must be byte for byte those of the
// clean reference rounds: nothing of the late call is inherited.
//
// Not built under -race, by design: the late call and the event loop touch the
// same released Context, and nothing the race detector can see orders them (the
// native engines read and write the socket through golang.org/x/sys/unix,
// whose race annotations are not those of the client's net.Conn, and io_uring's
// completions carry none). The detector reports the misuse itself, a goroutine
// using a Context the program no longer owns, which is what the documented
// limit of celeris#1575 is about; it is not what this test checks. The same
// state logic runs under -race in context_gap_1598_test.go (one goroutine, every
// exported response method), and this test runs without -race in CI in the step
// "celeris#890 allocation guards and alloc-count tests, without -race (skipping
// forbidden)", which tallies it by name.

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/goceleris/celeris"
)

// kw1598GapCalls are the Context's response methods a goroutine that kept the
// Context calls in the gap (M1). Those with an error result must return one;
// none may panic, and none may leave anything to request 2 (celeris#1598 (i)
// and (ii); the complete list runs in context_gap_1598_test.go).
var kw1598GapCalls = []struct {
	name    string
	call    func(c *celeris.Context, tag string) error
	wantErr bool
}{
	{"Blob", func(c *celeris.Context, tag string) error { return c.Blob(200, "text/plain", []byte(tag)) }, true},
	{"String", func(c *celeris.Context, tag string) error { return c.String(200, "%s", tag) }, true},
	{"JSON", func(c *celeris.Context, tag string) error { return c.JSON(200, map[string]string{"k": tag}) }, true},
	{"NoContent", func(c *celeris.Context, _ string) error { return c.NoContent(204) }, true},
	{"Redirect", func(c *celeris.Context, tag string) error { return c.Redirect(302, "/"+tag) }, true},
	{"Status+StatusString", func(c *celeris.Context, tag string) error { return c.Status(418).StatusString(tag) }, true},
	{"Respond", func(c *celeris.Context, tag string) error { return c.Respond(200, tag) }, true},
	{"AbortWithStatus", func(c *celeris.Context, _ string) error { return c.AbortWithStatus(403) }, true},
	{"StreamWriter", func(c *celeris.Context, tag string) error {
		sw := c.StreamWriter()
		if sw == nil {
			return nil
		}
		if err := sw.WriteHeader(200, [][2]string{{"x-late", tag}}); err == nil {
			return nil
		}
		_, err := sw.Write([]byte(tag))
		return err
	}, true},
	{"SetHeader", func(c *celeris.Context, tag string) error { c.SetHeader("x-late", tag); return nil }, false},
	{"AddHeader", func(c *celeris.Context, tag string) error { c.AddHeader("x-late", tag); return nil }, false},
	{"SetCookie", func(c *celeris.Context, tag string) error {
		c.SetCookie(&celeris.Cookie{Name: "late", Value: tag})
		return nil
	}, false},
	{"Status", func(c *celeris.Context, _ string) error { c.Status(418); return nil }, false},
	{"Abort", func(c *celeris.Context, _ string) error { c.Abort(); return nil }, false},
	{"BufferResponse", func(c *celeris.Context, _ string) error { c.BufferResponse(); return nil }, false},
	{"CaptureResponse", func(c *celeris.Context, _ string) error { c.CaptureResponse(); return nil }, false},
}

func TestKeptContextGapCallLeavesTheNextRequestExact1598(t *testing.T) {
	for _, e := range kw1598Engines {
		t.Run(e.name, func(t *testing.T) {
			for _, m := range kw1598GapCalls {
				r1 := func(srv *kw1598Server, c *celeris.Context) error {
					id, rd := srv.round(c)
					var errs string
					if err := c.Blob(200, "text/plain", []byte("r1-body")); err != nil {
						errs = "Blob: " + err.Error()
					}
					if rd.spawn {
						go func(c *celeris.Context) {
							<-rd.fire
							out := map[string]error{}
							func() {
								defer func() {
									if p := recover(); p != nil {
										out["panic"] = fmt.Errorf("%v", p)
									}
								}()
								out[m.name] = m.call(c, fmt.Sprintf("@@LATE%d@@", id))
							}()
							rd.late <- out
						}(c)
					}
					rd.r1 <- c.RemoteAddr() + "|" + errs
					return nil // WITHOUT Detach; c is kept by the goroutine
				}
				t.Run(m.name, func(t *testing.T) {
					srv := kw1598Start(t, e, r1)
					for _, variant := range []string{"stream", "plain"} {
						row := kw1598Row{moment: "M1", barrier: true, rounds: 3}
						var ref []byte
						for i := range 2 {
							got, _, _ := kw1598Run(t, srv, newKw1598Round(variant, row, false, i))
							if ref == nil {
								ref = got
							} else if !bytes.Equal(ref, got) {
								t.Fatalf("%s: the reference rounds differ: %q and %q", variant, ref, got)
							}
						}
						for i := range row.rounds {
							got, gap, late := kw1598Run(t, srv, newKw1598Round(variant, row, true, i))
							if p := late["panic"]; p != nil {
								t.Fatalf("%s round %d: %s in the gap panicked: %v", variant, i, m.name, p)
							}
							if m.wantErr && late[m.name] == nil {
								t.Errorf("%s round %d: %s in the gap returned nil, want an error", variant, i, m.name)
							}
							if len(gap) > 0 || !bytes.Equal(ref, got) {
								t.Errorf("%s round %d: gap bytes %q; request 2 and /ping got\n%q\nwant\n%q", variant, i, gap, got, ref)
							}
						}
					}
				})
			}
		})
	}
}
