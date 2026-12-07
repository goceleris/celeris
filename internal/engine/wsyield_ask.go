//go:build !yieldoff

package engine

// WSYieldAsk is what the delivery wrappers of the epoll and io_uring engines
// store in the loop's wsPending flag when the frame tracker asks for the
// yield. It is true in every build except one made with -tags yieldoff, the
// placement control of a measurement: that build has the same code at the same
// addresses in every function (the constant is one immediate byte of each
// wrapper) and never yields. Never set the tag in a build that is shipped.
//
// The build tags are recorded in the binary, so a build with a tag has data
// 32 bytes further than one without. To compare yields on and off with
// nothing else different, build the "on" side with -tags yieldnop, a tag of
// the same length that this package does not look at: both sides then have
// every section at the same address.
const WSYieldAsk = true
