package timeout

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"

	"github.com/goceleris/celeris/middleware/internal/testutil"
)

// unprintable1651 is a panic value whose Error panics with the value itself:
// fmt recovers the first panic, and printing that panic value panics again,
// which fmt re-raises (celeris#1651). The preemptive handler's goroutine
// formats the recovered value; a panic out of its deferred recover would end
// the process.
type unprintable1651 struct{}

func (u *unprintable1651) Error() string { panic(u) }

// TestPreemptiveUnprintablePanicValue1651: the request is answered with a 500
// that names the value's type, and the test binary is still alive.
func TestPreemptiveUnprintablePanicValue1651(t *testing.T) {
	mw := New(Config{Timeout: time.Second, Preemptive: true})
	chain := []celeris.HandlerFunc{mw, func(*celeris.Context) error { panic(&unprintable1651{}) }}
	_, err := testutil.RunChain(t, chain, "GET", "/boom")
	testutil.AssertHTTPError(t, err, 500)
	var he *celeris.HTTPError
	if !errors.As(err, &he) {
		t.Fatal("expected *HTTPError")
	}
	if want := "panic: panic value of type *timeout.unprintable1651"; !strings.HasPrefix(he.Message, want) {
		t.Fatalf("message = %q, want prefix %q", he.Message, want)
	}
}
