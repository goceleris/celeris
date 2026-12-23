package portcheck

import (
	"errors"
	"strings"
	"syscall"
	"testing"
)

// TestRefusalTexts1654 pins the start errors celeris#1654 rewords, and that
// the others stay as they were.
func TestRefusalTexts1654(t *testing.T) {
	text := func(share int) string {
		return (&InUseError{Addr: "127.0.0.1:8080", Err: syscall.EADDRINUSE, Share: share}).Error()
	}
	head := `celeris: another listener holds the address "127.0.0.1:8080" (bind: ` + syscall.EADDRINUSE.Error() + ")"

	// A handed socket still open in another process: the std engine is the
	// way, and Config.ReusePort, which cannot serve it, is not offered.
	handed := text(ShareHandedOver)
	for _, want := range []string{head, "still open elsewhere", "socket-activation manager",
		"The std engine is the way to serve a socket shared with another process",
		"a descriptor hand-off works on the std engine only"} {
		if !strings.Contains(handed, want) {
			t.Errorf("ShareHandedOver text does not say %q:\n%s", want, handed)
		}
	}
	if strings.Contains(handed, "ReusePort") {
		t.Errorf("ShareHandedOver text sends the reader to Config.ReusePort:\n%s", handed)
	}

	// The port taken in the moment between the hand-over and the bind: what
	// happened, and the two ways that have no such moment.
	gap := text(ShareTakenInGap)
	for _, want := range []string{head, "had no listener for a moment", "another socket took it",
		"Start the server on Config.Addr, where the engine holds its own port with no such moment",
		"hand the listener to the std engine"} {
		if !strings.Contains(gap, want) {
			t.Errorf("ShareTakenInGap text does not say %q:\n%s", want, gap)
		}
	}
	if strings.Contains(gap, "ReusePort") {
		t.Errorf("ShareTakenInGap text sends the reader to Config.ReusePort:\n%s", gap)
	}

	// The other texts are unchanged.
	if got, want := text(ShareOK), head+"; set Config.ReusePort to share the address on purpose"; got != want {
		t.Errorf("ShareOK text changed:\n got %s\nwant %s", got, want)
	}
	if got, want := text(ShareUnknown), head+"; set Config.ReusePort to share the address on purpose"; got != want {
		t.Errorf("ShareUnknown text changed:\n got %s\nwant %s", got, want)
	}
	if got, want := text(ShareNo), head+"; it does not share the address (it has no SO_REUSEPORT, or it belongs to another user), so Config.ReusePort cannot help: stop it first"; got != want {
		t.Errorf("ShareNo text changed:\n got %s\nwant %s", got, want)
	}

	// TakenInGap rewords an *InUseError and leaves any other error alone.
	in := &InUseError{Addr: "127.0.0.1:8080", Err: syscall.EADDRINUSE, Share: ShareNo}
	var out *InUseError
	if err := TakenInGap(in); !errors.As(err, &out) || out.Share != ShareTakenInGap || !errors.Is(err, ErrAddrInUse) || !errors.Is(err, syscall.EADDRINUSE) {
		t.Errorf("TakenInGap(%v) = %v; want a ShareTakenInGap *InUseError matching ErrAddrInUse and EADDRINUSE", in, err)
	}
	other := errors.New("not a refusal")
	if err := TakenInGap(other); err != other {
		t.Errorf("TakenInGap changed a non-refusal: %v", err)
	}
}
