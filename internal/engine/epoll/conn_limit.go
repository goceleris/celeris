//go:build linux

package epoll

import "github.com/goceleris/celeris/internal/limit"

// ConnLimiter returns the server-wide connection limiter of Config.MaxConns,
// nil when the user set none. The accept path is in loop.go (reserveConn,
// releaseConn, acceptAll), where the limit is applied before accept4 is called.
func (e *Engine) ConnLimiter() *limit.Limiter { return e.cfg.ConnLimiter }
