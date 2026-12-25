// Package cutanswer1787test holds the end-to-end tests of two answers a handler
// does not write itself, on every engine (epoll, io_uring, adaptive, std), on
// HTTP/1.1 and HTTP/2 cleartext, on an inline and an Async route:
//
//   - a handler that fails (an error or a panic) after its response began and
//     did not Close: the client never takes the cut body for a whole one
//     (celeris#1787);
//   - a handler that sends nothing: the empty 200 carries the headers and
//     cookies it set, detached or not (celeris#1788).
//
// It has no code of its own: the tests are in the _test files. It is a package
// of its own for the reasons given in internal/swclose1766test.
package cutanswer1787test
