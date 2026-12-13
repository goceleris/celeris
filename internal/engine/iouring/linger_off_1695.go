//go:build linux && celeris_nolinger

package iouring

// lingerOn is off in a celeris_nolinger build (see linger_on_1695.go).
const lingerOn = false
