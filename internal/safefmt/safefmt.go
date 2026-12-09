// Package safefmt formats a recovered panic value without panicking.
//
// fmt recovers a panic out of a value's Error, String or Format method and
// prints "%!v(PANIC=Error method: ...)" in its place, but only one level deep:
// when printing that second panic value panics again (a method that panics
// with its own receiver, say), fmt re-panics. Inside a deferred recover that
// panic leaves the deferred function, and the runtime then ends the process
// with "panic while printing panic value" (celeris#1651, celeris#844).
package safefmt

import "fmt"

// Sprint returns fmt.Sprint(v). When printing v panics past what fmt
// recovers, it returns a fixed text with v's dynamic type instead, e.g.
// "panic value of type *pkg.T (its Error, String or Format method panicked)".
// The panic is not printed: its value is the one that could not be.
//
// It is meant for a value that came out of recover(), and runs only after a
// panic. The result is always a fresh string, never v itself, so a string
// panic value that views a reused buffer is copied, as fmt.Sprint copies it.
// It allocates what fmt.Sprint allocates and nothing more.
func Sprint(v any) (s string) {
	defer func() {
		if recover() != nil {
			s = fallback(v)
		}
	}()
	return fmt.Sprint(v)
}

// Error returns err.Error(): the Error method itself, not fmt's view of err,
// so an error that is also a fmt.Formatter or a fmt.Stringer reads as its
// Error says, byte for byte. When Error panics, it returns the same fixed text
// as Sprint. It is for a site that called err.Error() on a recovered value and
// must keep printing exactly that.
func Error(err error) (s string) {
	defer func() {
		if recover() != nil {
			s = fallback(err)
		}
	}()
	return err.Error()
}

// fallback is the text for a value that cannot be printed. %T reads the type
// through reflect and calls no method of v.
func fallback(v any) string {
	return fmt.Sprintf("panic value of type %T (its Error, String or Format method panicked)", v)
}
