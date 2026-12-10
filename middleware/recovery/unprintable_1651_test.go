package recovery

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/goceleris/celeris"

	"github.com/goceleris/celeris/middleware/internal/testutil"
)

// unprintable1651 is a panic value whose Error panics with the value itself:
// fmt recovers the first panic, and printing that panic value panics again,
// which fmt re-raises (celeris#1651). Before the fix, formatPanic called Error
// directly and the panic left the middleware's deferred recover.
type unprintable1651 struct{}

func (u *unprintable1651) Error() string { panic(u) }

// stringerSelf1651 is the same for a value that is not an error.
type stringerSelf1651 struct{}

func (s stringerSelf1651) String() string { panic(s) }

const unprintableText1651 = "panic value of type *recovery.unprintable1651"

// TestRecoveryUnprintablePanicValue1651: each path of the middleware answers a
// handler panic with a value fmt cannot print, logs its type, and returns; a
// panic out of the middleware would end the test binary.
func TestRecoveryUnprintablePanicValue1651(t *testing.T) {
	t.Run("answered 500", func(t *testing.T) {
		buf := &bytes.Buffer{}
		mw := New(Config{Logger: slog.New(slog.NewTextHandler(buf, nil))})
		chain := []celeris.HandlerFunc{mw, func(*celeris.Context) error { panic(&unprintable1651{}) }}
		rec, err := testutil.RunChain(t, chain, "GET", "/boom")
		testutil.AssertNoError(t, err)
		testutil.AssertStatus(t, rec, 500)
		if !strings.Contains(buf.String(), unprintableText1651) {
			t.Errorf("log does not name the value's type:\n%s", buf.String())
		}
	})
	t.Run("ErrorHandler panics with it", func(t *testing.T) {
		buf := &bytes.Buffer{}
		mw := New(Config{
			Logger:          slog.New(slog.NewTextHandler(buf, nil)),
			DisableLogStack: true,
			ErrorHandler:    func(*celeris.Context, error) error { panic(&unprintable1651{}) },
		})
		chain := []celeris.HandlerFunc{mw, func(*celeris.Context) error { panic("first") }}
		rec, err := testutil.RunChain(t, chain, "GET", "/boom")
		testutil.AssertNoError(t, err)
		testutil.AssertStatus(t, rec, 500)
		if !strings.Contains(buf.String(), "panic in error handler") || !strings.Contains(buf.String(), unprintableText1651) {
			t.Errorf("log does not record the error handler's panic by type:\n%s", buf.String())
		}
	})
	t.Run("ErrorHandler gets a non-error one", func(t *testing.T) {
		var got error
		mw := New(Config{
			DisableLogStack: true,
			ErrorHandler: func(c *celeris.Context, err error) error {
				got = err
				return c.String(500, "handled")
			},
		})
		chain := []celeris.HandlerFunc{mw, func(*celeris.Context) error { panic(stringerSelf1651{}) }}
		rec, err := testutil.RunChain(t, chain, "GET", "/boom")
		testutil.AssertNoError(t, err)
		testutil.AssertStatus(t, rec, 500)
		testutil.AssertBodyContains(t, rec, "handled")
		if !errors.Is(got, ErrPanic) || !strings.Contains(got.Error(), "panic value of type recovery.stringerSelf1651") {
			t.Errorf("ErrorHandler got %v, want ErrPanic naming the value's type", got)
		}
	})
	t.Run("after the response is committed", func(t *testing.T) {
		mw := New(Config{DisableLogStack: true})
		chain := []celeris.HandlerFunc{mw, func(c *celeris.Context) error {
			_ = c.String(200, "ok")
			panic(&unprintable1651{})
		}}
		rec, err := testutil.RunChain(t, chain, "GET", "/late")
		testutil.AssertStatus(t, rec, 200)
		if !errors.Is(err, ErrPanicResponseCommitted) || !strings.Contains(err.Error(), unprintableText1651) {
			t.Fatalf("err = %v, want ErrPanicResponseCommitted naming the value's type", err)
		}
	})
}

// formatterError1651 is an error whose Format prints something other than its
// Error. The middleware logs an error panic value by its Error method, as it
// did before celeris#1651: the fix for a value that cannot be printed must not
// change what a printable one prints.
type formatterError1651 struct{}

func (formatterError1651) Error() string              { return "the Error text" }
func (formatterError1651) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("the Format text")) }

// TestRecoveryLogsAnErrorByItsErrorMethod1651 pins that an error panic value
// is logged with its Error text, not fmt's Format text.
func TestRecoveryLogsAnErrorByItsErrorMethod1651(t *testing.T) {
	if fmt.Sprint(formatterError1651{}) != "the Format text" {
		t.Fatal("premise: fmt must print the Format text for formatterError1651")
	}
	buf := &bytes.Buffer{}
	mw := New(Config{Logger: slog.New(slog.NewTextHandler(buf, nil))})
	chain := []celeris.HandlerFunc{mw, func(*celeris.Context) error { panic(formatterError1651{}) }}
	rec, err := testutil.RunChain(t, chain, "GET", "/boom")
	testutil.AssertNoError(t, err)
	testutil.AssertStatus(t, rec, 500)
	out := buf.String()
	if !strings.Contains(out, `error="the Error text"`) || strings.Contains(out, "the Format text") {
		t.Errorf("the panic record does not carry the Error text alone:\n%s", out)
	}
}
