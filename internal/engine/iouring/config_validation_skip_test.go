package iouring

import (
	"fmt"
	"strings"
	"testing"
)

// A config validation error is not a host limit. New refuses a Config that
// fails resource.Config.Validate with "config validation: <first error>"
// (iouring, epoll, std and adaptive build it alike, and the root package
// tests pin the prefix), before it looks at the kernel. A test that turns an
// error of New into a skip, as skipOrFail656 and the raw skips of this
// package did for every error, would skip for good on a Config the test
// built wrong, "workers must be >= 2 if set, got 1" for one, and on a host
// whose RLIMIT_MEMLOCK is the 8 MiB default of a hosted runner nothing would
// say so. Such an error fails the test; only what the host cannot do (ring
// ENOMEM, no io_uring tier, no multishot receive) skips.
//
// The error is told by its text, in the test helpers only: no sentinel
// exists, and one would be a change to the four New functions and to
// Server.Start, for a distinction no caller outside the tests draws.

// configValidationText is what every config validation error carries.
const configValidationText = "config validation: "

// isConfigValidation reports whether err is, or wraps, a config validation
// error from an engine's New.
func isConfigValidation(err error) bool {
	return err != nil && strings.Contains(err.Error(), configValidationText)
}

// failOnConfigValidation fails tb when the reason it is about to skip with
// (format and args, the arguments of a Skipf) is a config validation error:
// the error among args, or its text in the message, which also covers an
// error that reached the format as a string.
func failOnConfigValidation(tb testing.TB, format string, args ...any) {
	tb.Helper()
	msg := fmt.Sprintf(format, args...)
	bad := strings.Contains(msg, configValidationText)
	for _, a := range args {
		if err, ok := a.(error); ok && isConfigValidation(err) {
			bad = true
		}
	}
	if bad {
		tb.Fatal(msg + " -- a config validation error is a Config the test got wrong, not a host that cannot run io_uring: never a skip")
	}
}

// skipHost is tb.Skipf for a reason that is a host limit: it fails tb instead
// when the reason is a config validation error (failOnConfigValidation).
func skipHost(tb testing.TB, format string, args ...any) {
	tb.Helper()
	failOnConfigValidation(tb, format, args...)
	tb.Skipf(format, args...)
}
