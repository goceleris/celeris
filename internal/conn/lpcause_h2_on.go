//go:build lpcause

package conn

// LPCAUSE diag (throwaway branches ab/job2diag-*, not for merge; built only
// with -tags lpcause). The release build has no such function.

// LPCDiagH2 reports, for the engine's per-loop diag line, the response bytes
// the connection holds (stream.OutboundBudget is the cap), whether a handler of
// it runs on the shared HTTP/2 goroutine pool, its open streams, and whether a
// stream has response DATA buffered for the client's WINDOW_UPDATE. Each read
// takes its own lock or is one atomic load; call it on the loop thread, not
// under s.mu.
func LPCDiagH2(s *H2State) (held int64, poolRunning bool, streams int, outboundPending bool) {
	if s == nil || s.processor == nil {
		return 0, false, 0, false
	}
	m := s.processor.GetManager()
	return m.OutboundHeld(), s.processor.PoolHandlersRunning(), m.CountActiveStreams(), s.processor.OutboundPending()
}
