//go:build linux

package epoll

// recreateListenSocket is the call runLoop makes to re-create the listen socket after a ResumeAccept
// (the placement control for celeris#1573, never merged: the candidate makes the same call through a
// method of this name). Not inlined, so that runLoop has the shape it has in the candidate.
//
//go:noinline
func (l *Loop) recreateListenSocket() (int, error) {
	return createListenSocket(l.cfg.Addr, !l.cfg.DisableDeferAccept)
}
