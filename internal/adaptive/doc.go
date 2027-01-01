//go:build linux

// Package adaptive implements a dual-engine controller that dynamically switches
// between io_uring and epoll based on runtime telemetry.
//
// The adaptive [Engine] starts one sub-engine and builds the other when a
// switch first needs it. The controller samples the active engine and switches
// on its connections per event loop: it switches up at 12 per loop for a small
// request and response, at 1.9 for a request that reads at least 2 KiB, and at 2 for a
// connection per request (from 1000 requests a second), and at 24 below that
// rate. Only the connections a switch can move are counted: WebSocket and SSE
// streams and HTTP/2 (h2c) connections stay on epoll and do not count, so a
// server that holds only such connections never switches up. It goes back to epoll only when the server has been idle for the last 60
// seconds (at most one request and 16 KiB a second on average, counted over
// both sub-engines, with fewer than 12 connections per event loop). Traffic of
// any kind, including WebSocket and HTTP/2 pings, counts as activity, so a gap
// between requests or cells and load that is still running leave it on io_uring,
// as do clients that keep pinging. It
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
