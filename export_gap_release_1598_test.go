//go:build linux && !race

package celeris

// ReleasedForTest1598 is Context.released for the gap tests of celeris#1598 in
// package celeris_test (context_gap_wait_release_1598_linux_norace_test.go). It
// reads the Context's stream pointer and nothing behind it.
func ReleasedForTest1598(c *Context) bool { return c.released() }
