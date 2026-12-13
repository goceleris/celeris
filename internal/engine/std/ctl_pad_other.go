//go:build !amd64 && !arm64

package std

// THROWAWAY, not for merge: size padding of the placement control (celeris#1713 cost read).
const ctlPadN = 0
