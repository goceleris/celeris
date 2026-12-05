//go:build linux

package iouring

// WSYields is the number of websocket yields every worker of the process has
// made so far (for the external test of CELERIS_WS_YIELD).
func WSYields() uint64 { return wsYields.Load() }
