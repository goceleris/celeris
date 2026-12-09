//go:build !amd64 && !arm64

package sse

// ctlPad1538 is empty on the architectures the control is not sized for.
func ctlPad1538(uint64) {}
