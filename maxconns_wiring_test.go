package celeris

import "testing"

// Config.MaxConns reaches the engines as the user's value and nothing else:
// unset is no limit (a negative value never gets this far: Validate refuses it
// when the server starts, see #1530). resource.Resources.Resolve() has a
// default of 65536 for MaxConns, which is a sizing figure and not a limit; the
// engines read Resources.MaxConns, so it must stay 0 for a server that set none.
func TestMaxConnsWiring(t *testing.T) {
	for _, n := range []int{0} {
		rc := Config{MaxConns: n}.toResourceConfig().WithDefaults()
		if rc.Resources.MaxConns != 0 {
			t.Errorf("MaxConns %d reaches the engines as %d, want 0 (no limit)", n, rc.Resources.MaxConns)
		}
		if l := rc.ConnLimit(); l != nil {
			t.Errorf("MaxConns %d builds a limiter of %d", n, l.Max())
		}
	}
	rc := Config{}.toResourceConfig().WithDefaults()
	if rc.Resources.MaxConns != 0 || rc.ConnLimit() != nil {
		t.Errorf("an unset Config builds a limit: Resources.MaxConns=%d", rc.Resources.MaxConns)
	}
	if got := rc.Resources.Resolve().MaxConns; got != 65536 {
		t.Errorf("PREMISE: Resolve().MaxConns = %d for an unset MaxConns; the trap this test guards moved", got)
	}
	rc = Config{MaxConns: 1234}.toResourceConfig().WithDefaults()
	if l := rc.ConnLimit(); l == nil || l.Max() != 1234 {
		t.Errorf("MaxConns 1234 builds %v", l)
	}
}
