//go:build linux

package adaptive

import "sync/atomic"

// The points of a switch at which switchHoldHook runs, all with e.mu held.
const (
	// SwitchHoldBuild: a lazy standby has been built by its factory and is not
	// recorded or listening yet (buildAndStartStandby, before its Listen).
	SwitchHoldBuild = "build"
	// SwitchHoldCommit: the incoming engine has been built (or found in its
	// slot) and published, and the switch has not resumed or committed it.
	SwitchHoldCommit = "commit"
	// SwitchHoldResumed: the incoming engine has been resumed and the switch
	// is about to commit it (active.Store).
	SwitchHoldResumed = "resumed"
)

// switchHoldHook is a test seam: nil in production and set only by tests,
// which cannot otherwise hold a switch open at a known point. When set,
// performSwitch runs it on the switching goroutine while it holds e.mu, at
// each of the points above, with that point's name: the moments a Shutdown
// that arrives waits behind the switch for e.mu. A test blocks in it to make
// that wait as long as it needs.
//
// It is read through an atomic pointer, so a test arming it while the engine
// runs is not a data race, and it costs one atomic load at each of those
// points of a switch, nothing on a request's path.
var switchHoldHook atomic.Pointer[func(stage string)]

// SetSwitchHoldHook makes every adaptive switch of this process run f while
// it holds the engine's lock, at the points SwitchHoldBuild, SwitchHoldCommit
// and SwitchHoldResumed (see switchHoldHook), until the returned function is
// called,
// which puts back what was set before, but only if this call's hook is still
// the one installed. Tests only: the hook is process-wide, so a test that sets
// it runs no other adaptive switch meanwhile.
func SetSwitchHoldHook(f func(stage string)) (restore func()) {
	var p *func(stage string)
	if f != nil {
		p = &f
	}
	prev := switchHoldHook.Swap(p)
	return func() { switchHoldHook.CompareAndSwap(p, prev) }
}
