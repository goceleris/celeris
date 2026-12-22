// Package h2cclose1759test holds the end-to-end tests of a Close answer over h2c
// (celeris#1759): a Client.Close, a ClientPolicyClose or a Broker policy Close
// while the stream's write waits for the client's flow-control window, on every
// engine the runner has, with a raw h2c client.
//
// It has no code of its own: the tests are in the _test files. They live in a
// package of their own, not in middleware/sse, so that the middleware/sse test
// binary (which already takes most of its CI budget under -race and coverage) is
// not made longer by them, and this one runs beside it in the same `go test`
// invocation with its own timeout. They use only the public sse API and the
// internal seams of the engines (stream.SetAbortStallBoundForTest,
// std.SetAbortStallBoundForTest), which tests alone call. The compile-time layout
// test of sse.Client, and the hold-limit cells (they need the in-package
// SetHoldLimit), stay in middleware/sse, which has the unexported names.
package h2cclose1759test
