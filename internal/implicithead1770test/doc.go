// Package implicithead1770test holds the end-to-end tests of the implicit 200
// head of a [celeris.StreamWriter] (celeris#1770): a Write or Flush that is the
// first call, with no WriteHeader before it, sends status 200 and the Context's
// response headers first, on every engine and protocol, as net/http does for a
// handler that writes without WriteHeader (a Close as the first call is not an
// implicit head: its answer is celeris#1766's), and the Context's headers join
// an explicit WriteHeader's (celeris#1772). The clients are a raw
// TCP client that reads the exact bytes (HTTP/1.1) and a raw h2c client that
// records every frame, on epoll, io_uring, adaptive and std.
//
// It has no code of its own: the tests are in the _test files. It is a package
// of its own, as swclose1766test is, so that ./test/server and the root
// package keep their binaries and time limits. Its path holds no "/test/"
// directory, no "adaptive" and no "websocket" element.
//
// The helpers in helpers_test.go and engines_*_test.go are copied from
// internal/swclose1766test (a test helper cannot be imported), with the HEAD
// method, the response headers of every h2 response and a head-only read added.
package implicithead1770test
