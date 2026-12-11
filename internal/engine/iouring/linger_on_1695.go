//go:build linux && !celeris_nolinger

package iouring

// lingerOn switches the lingering close on (celeris#1695). The build tag
// celeris_nolinger turns it off: CI builds the wire tests that way and
// requires them to fail.
const lingerOn = false
