//go:build linux

// Package adaptive implements a dual-engine controller that dynamically switches
// between io_uring and epoll based on runtime telemetry.
//
// The adaptive [Engine] starts one sub-engine and builds the other when a
// switch first needs it. The controller samples the active engine and switches
// on its connections per event loop, with a lower limit (12) for the switch back than the up limit (24 under 1000 requests a second, 12, or 2 for a request with a body or a connection per request above it), and only after an idle window.
// It goes back to epoll only after the server has been idle for 60 seconds (at
// most one request and 16 KiB a second on average, counted over both
// sub-engines, with fewer than 12 connections per event loop), so a gap between
// requests or cells and load that is still running leave it on io_uring. It
// also goes back to epoll when the error rate of io_uring is high. After
// three switches within five minutes, the controller stops load-driven switches
// down to epoll for at least five minutes. An error-rate revert to epoll still
// goes through. It still switches up to io_uring as it would outside the lock,
// unless an error-rate revert set the lock.
//
// Users select the adaptive engine via celeris.Config{Engine: celeris.Adaptive}.
// It is the default engine on Linux.
//
// # Documentation
//
// Full guides and examples: https://goceleris.dev/docs/engines
package adaptive
