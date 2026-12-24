package implicithead1770test

import (
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris"
)

// celeris#1770 / #1772: the merge matches names case-insensitively, on the wire. A
// handler sets headers on the Context (some with a MIXED-CASE name through
// SetHeaderTrust, which keeps the key as given) and gives the head headers of its own
// in another case:
//
//	Context content-type "b"        caller "Content-Type" "a"      -> one content-type: a
//	Context x-mixed "bctx"          caller "X-Mixed" "acaller"     -> one x-mixed: acaller
//	Context "X-Mixed2" (trusted)    caller "x-mixed2" "acaller2"   -> one x-mixed2: acaller2
//	Context set-cookie "a=1"        caller "Set-Cookie" "a=1"      -> set-cookie a=1 once
//	Context "SET-COOKIE" (trusted) "b=2"   caller "set-cookie" "c=3" -> b=2 and c=3 both
//	Context vary "Origin"           caller "VARY" "Origin"         -> vary Origin once
func registerMergeCase1770(s *celeris.Server, _ *rec1770) {
	s.GET("/mc", func(c *celeris.Context) error {
		c.SetHeader("content-type", "b")
		c.SetHeader("x-mixed", "bctx")
		c.SetHeaderTrust("X-Mixed2", "bctx2")
		c.AddHeader("set-cookie", "a=1")
		c.SetHeaderTrust("SET-COOKIE", "b=2")
		c.AddHeader("vary", "Origin")
		sw := c.StreamWriter()
		if sw == nil {
			return celeris.NewHTTPError(500, "no stream writer")
		}
		if err := sw.WriteHeader(200, [][2]string{
			{"Content-Type", "a"}, {"X-Mixed", "acaller"}, {"x-mixed2", "acaller2"},
			{"Set-Cookie", "a=1"}, {"set-cookie", "c=3"}, {"VARY", "Origin"},
		}); err != nil {
			return err
		}
		if _, err := sw.Write([]byte(bodyHello1770)); err != nil {
			return err
		}
		return sw.Close()
	}).Async()
}

func checkMergeCase1770(t *testing.T, list [][2]string) {
	t.Helper()
	count := func(name, val string) int {
		n := 0
		for _, f := range list {
			if strings.EqualFold(f[0], name) && (val == "" || f[1] == val) {
				n++
			}
		}
		return n
	}
	for _, w := range []struct {
		name, val string
		n         int
	}{
		{"content-type", "", 1}, {"content-type", "a", 1},
		{"x-mixed", "", 1}, {"x-mixed", "acaller", 1},
		{"x-mixed2", "", 1}, {"x-mixed2", "acaller2", 1},
		{"set-cookie", "a=1", 1}, {"set-cookie", "b=2", 1}, {"set-cookie", "c=3", 1}, {"set-cookie", "", 3},
		{"vary", "Origin", 1}, {"vary", "", 1},
	} {
		if got := count(w.name, w.val); got != w.n {
			t.Errorf("%q %q appears %d times, want %d: %v", w.name, w.val, got, w.n, list)
		}
	}
}

func TestMergeCaseInsensitive1770(t *testing.T) {
	for _, cell := range cells1770(t) {
		t.Run(cell.name, func(t *testing.T) {
			srv := startServer1770(t, cell, registerMergeCase1770)
			t.Run("h1", func(t *testing.T) {
				c := dialH1(t, srv.addr)
				c.send("/mc")
				r := c.readResponse(false)
				if r.err != nil {
					t.Fatalf("the response is not whole: %v; raw %q", r.err, r.raw)
				}
				t.Logf("MERGECASE %s h1: %v", cell.name, r.list)
				checkMergeCase1770(t, r.list)
			})
			t.Run("h2c", func(t *testing.T) {
				c := dialH2(t, srv.addr)
				c.get(1, "/mc")
				ended := c.waitEnded(1, readTimeout1770)
				time.Sleep(30 * time.Millisecond)
				fs := c.stream(1)
				if !ended || len(fs) == 0 || fs[0].typ != http2.FrameHeaders {
					t.Fatalf("stream 1: ended %v frames %s", ended, describe1770(fs))
				}
				t.Logf("MERGECASE %s h2c: %v", cell.name, fs[0].list)
				checkMergeCase1770(t, fs[0].list)
			})
		})
	}
}
