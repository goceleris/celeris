// Package keepalive1786test holds the end-to-end tests of TCP keep-alive on
// accepted connections (celeris#1786), on every engine (epoll, io_uring,
// adaptive, std): the socket options of an accepted socket, and a peer that
// vanishes without a FIN while its connection has nothing to send.
//
// It has no code of its own: the tests are in the _test files. It is a package
// of its own so that the vanished-peer test can be run as root by itself. The
// adaptive switch is tested in internal/adaptive, which can force one.
package keepalive1786test
