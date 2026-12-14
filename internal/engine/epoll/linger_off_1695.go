//go:build linux && celeris_nolinger

package epoll

// lingerOn is off in a celeris_nolinger build (see linger_on_1695.go): the
// engine closes as it did before the lingering close (celeris#1695).
const lingerOn = false
