//go:build linux && !celeris_nolinger

package epoll

// lingerOn switches the lingering close on (celeris#1695). The build tag
// celeris_nolinger turns it off: CI builds the wire tests that way and
// requires them to fail, which shows the tests see the truncation the linger
// prevents.
const lingerOn = false
