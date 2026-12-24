package deferlinger

import "testing"

// TestPauseStateHandOver1794: BeginHandOver marks the pause a hand-over, a
// later Begin (a PauseAccept that lands on it) makes it an ordinary pause
// again, and neither touches the other bit, the tcp_synack_retries=0 guard
// (celeris#1794). A nil PauseState is no hand-over.
func TestPauseStateHandOver1794(t *testing.T) {
	var none *PauseState
	if none.IsHandOver() {
		t.Error("a nil PauseState is a hand-over")
	}
	p := &PauseState{}
	if p.IsHandOver() {
		t.Error("a fresh PauseState is a hand-over")
	}
	p.BeginHandOver(nil, "test")
	if !p.IsHandOver() {
		t.Error("after BeginHandOver the pause is not a hand-over")
	}
	guard := p.Guard()
	p.Begin(nil, "test")
	if p.IsHandOver() {
		t.Error("a Begin after BeginHandOver left the pause a hand-over")
	}
	if p.Guard() != guard {
		t.Errorf("guard %v after Begin, %v after BeginHandOver: the same sysctl", p.Guard(), guard)
	}
	p.BeginHandOver(nil, "test")
	if !p.IsHandOver() {
		t.Error("a BeginHandOver after Begin is not a hand-over")
	}
}

// TestHandOverGraceHook1794: the wait is 250 ms unless a test sets it.
func TestHandOverGraceHook1794(t *testing.T) {
	if got := HandOverGrace(); got != DefaultHandOverGrace {
		t.Errorf("HandOverGrace = %v, want %v", got, DefaultHandOverGrace)
	}
	old := SetHandOverGrace(DefaultHandOverGrace * 2)
	if got := HandOverGrace(); got != DefaultHandOverGrace*2 {
		t.Errorf("HandOverGrace after Set = %v", got)
	}
	SetHandOverGrace(old)
}
