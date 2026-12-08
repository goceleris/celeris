//go:build race || validation

package celeris

import "sync/atomic"

// keptContextCheck is true in a race build (Go sets the race tag under -race)
// and in a validation build (-tags validation). There a Context is never
// reused: its release retires it (retireContext), and every exported method
// of a retired Context panics (celeris#1575). See context_kept_nocheck.go for
// every other build.
const keptContextCheck = true

// keptPoison is the mark retireContext sets on a Context it retires. It is
// atomic: the goroutine that kept the Context reads it with no other order to
// the release, and a plain field would be reported by the race detector before
// the panic could name the mistake.
type keptPoison struct{ v atomic.Bool }

func (p *keptPoison) set()        { p.v.Store(true) }
func (p *keptPoison) isSet() bool { return p.v.Load() }

// panicIfKept panics when c was retired: its handler returned and the engine
// released it. method is the exported method the caller called. A detached
// Context is released only after its done function has been called and its
// handler has returned, so it is not retired before that. A nil c passes:
// EngineSupportsAsyncDetach answers false for one.
func (c *Context) panicIfKept(method string) {
	if c != nil && c.poison.isSet() {
		panic(keptContextMessage(method))
	}
}

// keptContextMessage is the panic of a method called on a retired Context;
// method is the exported method the caller called.
func keptContextMessage(method string) string {
	return "celeris: Context." + method + " called after its handler returned; a Context is valid only until its handler returns: call Detach() before returning to keep writing, or Copy() to keep reading"
}
