//go:build linux

package epoll

// WSYields is the number of websocket yields every loop of the process has
// made so far (for the external test of CELERIS_WS_YIELD).
func WSYields() uint64 { return wsYields.Load() }
