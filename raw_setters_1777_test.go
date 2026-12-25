package celeris

import "testing"

// celeris#1777: the "raw" rows of the h2 field-name cell are meaningful only if the
// Context really holds a MIXED-CASE name after SetHeaderTrust and SetResponseHeaders
// (SetHeader and AddHeader lowercase); and the merge, given such a Context name and
// the same name in another case from the caller, sends one header (the caller's).
func TestRawSettersKeepMixedCase1777(t *testing.T) {
	rec := &recordingStreamer835{}
	s := newKeptStream(rec)
	defer s.Release()
	c := acquireContext(s)
	c.SetHeader("X-Lowered", "1")
	c.SetHeaderTrust("X-Trust-Mixed", "2")
	has := func(name string) bool {
		for _, h := range c.respHeaders {
			if h[0] == name {
				return true
			}
		}
		return false
	}
	if has("X-Lowered") || !has("x-lowered") {
		t.Errorf("SetHeader did not lowercase: %v", c.respHeaders)
	}
	if !has("X-Trust-Mixed") {
		t.Errorf("SetHeaderTrust lowercased its key: %v", c.respHeaders)
	}
	c.SetResponseHeaders([][2]string{{"X-Raw-Mixed", "3"}})
	if !has("X-Raw-Mixed") {
		t.Errorf("SetResponseHeaders lowercased a key: %v", c.respHeaders)
	}
	// The merge: the Context's mixed-case name against the caller's lowercase one.
	got := mergeStreamHeaders(c.respHeaders, hs1770("x-raw-mixed", "caller"))
	if len(got) != 1 || got[0] != [2]string{"x-raw-mixed", "caller"} {
		t.Errorf("merge: %v, want the caller's header alone", got)
	}
	releaseContext(c)
}
