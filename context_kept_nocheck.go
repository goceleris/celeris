//go:build !race && !validation

package celeris

// keptContextCheck is false in a build without the race and validation tags:
// a Context is pooled and reused, and a method called on it after its handler
// returned is not detected (celeris#1575). Every exported method of Context
// begins with `if keptContextCheck { c.panicIfKept(...) }`; with the constant
// false the compiler drops the statement before it weighs the method for
// inlining, so it adds no instruction and no inlining cost. (A bare call of
// the empty function would add none of the first, but 3 to the inlining cost
// of every method.)
const keptContextCheck = false

// keptPoison takes no space here: Context's layout is the same as without it.
type keptPoison struct{}

func (*keptPoison) set() {}

func (*Context) panicIfKept(string) {}
