//go:build !yieldoff

package engine

// WSYieldAsk is what the delivery wrappers of the epoll and io_uring engines
// store in the loop's wsPending flag when the frame tracker asks for the
// yield. It is true in every build except one made with -tags yieldoff, the
// placement control of a measurement: that build has the same code at the same
// addresses in every function (the constant is one immediate byte of each
// wrapper) and never yields. Never set the tag in a build that is shipped.
const WSYieldAsk = true
