package safefmt

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"unsafe"
)

// selfPanic is the value of celeris#1651: its Error panics with the value
// itself, so fmt's recovery of the first panic panics again while printing it.
type selfPanic struct{}

func (u *selfPanic) Error() string { panic(u) }

// stringPanic's Error panics with a plain string, which fmt recovers.
type stringPanic struct{}

func (stringPanic) Error() string { panic("boom") }

// nilDeref's String dereferences its receiver: a nil one panics.
type nilDeref struct{ s string }

func (n *nilDeref) String() string { return n.s }

// formatPanic is a fmt.Formatter whose Format panics with itself.
type formatPanic struct{}

func (f *formatPanic) Format(fmt.State, rune) { panic(f) }

// formatString is a fmt.Formatter whose Format panics with a plain string.
type formatString struct{}

func (formatString) Format(fmt.State, rune) { panic("boom") }

// stringerSelf's String panics with the value itself, as selfPanic does.
type stringerSelf struct{}

func (s stringerSelf) String() string { panic(s) }

func TestSprint1651(t *testing.T) {
	cases := []struct {
		name string
		v    any
		want string
	}{
		{"plain string", "boom", "boom"},
		{"plain int", 42, "42"},
		{"plain error", errors.New("bad"), "bad"},
		{"nil", nil, "<nil>"},
		// fmt recovers a one-level panic itself; that text is fmt's own.
		{"Error panics with a string", stringPanic{}, "%!v(PANIC=Error method: boom)"},
		// fmt prints "<nil>" for a nil pointer receiver whose method panics.
		{"nil pointer receiver", (*nilDeref)(nil), "<nil>"},
		{"Formatter panics with a string", formatString{}, "%!v(PANIC=Format method: boom)"},
		// The re-panic: only these reach the fallback.
		{"Error panics with itself", &selfPanic{}, "panic value of type *safefmt.selfPanic (its Error, String or Format method panicked)"},
		{"String panics with itself", stringerSelf{}, "panic value of type safefmt.stringerSelf (its Error, String or Format method panicked)"},
		{"Formatter panics with itself", &formatPanic{}, "panic value of type *safefmt.formatPanic (its Error, String or Format method panicked)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Sprint(tc.v); got != tc.want {
				t.Errorf("Sprint = %q, want %q", got, tc.want)
			}
		})
	}
}

// formatterError is an error whose Format prints something other than its
// Error: Error must return the Error text, as err.Error() does.
type formatterError struct{}

func (formatterError) Error() string              { return "the Error text" }
func (formatterError) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("the Format text")) }
func (formatterError) String() string             { return "the String text" }

// errorStringPanic's Error panics with a string: Error recovers it.
type errorStringPanic struct{}

func (errorStringPanic) Error() string { panic("boom") }

// nilDerefError's Error dereferences its receiver.
type nilDerefError struct{ s string }

func (e *nilDerefError) Error() string { return e.s }

func TestError1651(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"plain error", errors.New("bad"), "bad"},
		{"Formatter and Stringer: the Error text", formatterError{}, "the Error text"},
		{"Error panics with a string", errorStringPanic{}, "panic value of type safefmt.errorStringPanic (its Error, String or Format method panicked)"},
		{"Error panics with itself", &selfPanic{}, "panic value of type *safefmt.selfPanic (its Error, String or Format method panicked)"},
		{"nil pointer receiver", (*nilDerefError)(nil), "panic value of type *safefmt.nilDerefError (its Error, String or Format method panicked)"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Error(tc.err); got != tc.want {
				t.Errorf("Error = %q, want %q", got, tc.want)
			}
		})
	}
	// The premise of the Formatter case: fmt would print the Format text.
	if s := fmt.Sprint(formatterError{}); s != "the Format text" {
		t.Fatalf("fmt.Sprint(formatterError{}) = %q; the case no longer tells Error from fmt", s)
	}
}

// TestErrorAllocsAsMethod1651: Error allocates what err.Error() allocates.
func TestErrorAllocsAsMethod1651(t *testing.T) {
	var err error = formatterError{}
	want := testing.AllocsPerRun(200, func() { _ = err.Error() })
	got := testing.AllocsPerRun(200, func() { _ = Error(err) })
	if got != want {
		t.Errorf("Error allocs = %v, err.Error() = %v", got, want)
	}
}

// TestFmtSprintRepanics1651 pins the premise: fmt.Sprint itself panics on
// the value, so the fallback is what stands between it and the process.
func TestFmtSprintRepanics1651(t *testing.T) {
	panicked := func() (p bool) {
		defer func() { p = recover() != nil }()
		_ = fmt.Sprint(&selfPanic{})
		return false
	}()
	if !panicked {
		t.Fatal("fmt.Sprint did not panic on a value whose Error panics with itself; the test value no longer covers the re-panic")
	}
}

// TestSprintCopiesAString1651: a string panic value comes back as a fresh
// string, never as the same bytes (a value may view a reused receive buffer).
func TestSprintCopiesAString1651(t *testing.T) {
	v := strings.Clone("view of a buffer")
	got := Sprint(v)
	if got != v {
		t.Fatalf("Sprint = %q, want %q", got, v)
	}
	if unsafe.StringData(got) == unsafe.StringData(v) {
		t.Fatal("Sprint returned the string panic value itself, not a copy")
	}
}

// TestSprintAllocsAsFmt1651: on a printable value the helper allocates what
// fmt.Sprint allocates and nothing more.
func TestSprintAllocsAsFmt1651(t *testing.T) {
	for _, v := range []any{"boom", errors.New("bad"), 42} {
		want := testing.AllocsPerRun(200, func() { _ = fmt.Sprint(v) })
		got := testing.AllocsPerRun(200, func() { _ = Sprint(v) })
		if got != want {
			t.Errorf("Sprint(%T) allocs = %v, fmt.Sprint = %v", v, got, want)
		}
	}
}
