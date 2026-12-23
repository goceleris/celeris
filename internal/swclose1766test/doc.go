// Package swclose1766test holds the end-to-end tests of what a
// [celeris.StreamWriter] puts on the wire, and returns, after a successful
// Close (celeris#1766): a late Write, Flush, second Close or WriteHeader, and a
// writer taken after the Close, on HTTP/1.1 (a raw TCP client that reads the
// exact bytes) and HTTP/2 cleartext (a raw h2c client that records every
// frame), on epoll, io_uring, adaptive and std.
//
// It has no code of its own: the tests are in the _test files. It is a package
// of its own, not part of ./test/server or of the root package, so that those
// binaries (./test/server runs at 78 to 81 per cent of its 780 s limit in the
// Coverage job) are not made longer, and so that it gets a binary and a
// timeout of its own in the race step of ci.yml and the Coverage job. Its path
// holds no "/test/" directory, no "adaptive" and no "websocket" element, which
// are the three patterns those jobs exclude from `go list ./...`.
package swclose1766test
