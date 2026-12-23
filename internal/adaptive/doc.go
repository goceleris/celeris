//go:build linux

// Package adaptive implements a dual-engine controller that dynamically switches
// between io_uring and epoll based on runtime telemetry.
//
// The adaptive [Engine] starts both sub-engines on the same port (via SO_REUSEPORT)
// and periodically evaluates their performance scores. If the standby engine's
// historical score exceeds the active engine's score by more than a threshold,
// the controller triggers a switch. After three switches within five minutes,
// the controller stops load-driven switches down to epoll for at least five
// minutes. An error-rate revert to epoll still goes through. It still switches
// up to io_uring as it would outside the lock, unless an error-rate revert set
// the lock.
//
// Users select the adaptive engine via celeris.Config{Engine: celeris.Adaptive}.
// It is the default engine on Linux.
//
// # Documentation
//
// Full guides and examples: https://goceleris.dev/docs/engines
package adaptive
