package ratelimit

// undoToken is the window token a test passes to undo: the window that
// currently counts the key on a sliding window limiter (the window the last
// allow counted in), or zero for the token bucket and for an unknown key.
func undoToken(l limiter, key string) int64 {
	sw, ok := l.(*slidingWindowLimiter)
	if !ok {
		return 0
	}
	for i := range sw.shards {
		s := &sw.shards[i]
		s.mu.Lock()
		w, found := s.windows[key]
		s.mu.Unlock()
		if found {
			return w.windowStart
		}
	}
	return 0
}
