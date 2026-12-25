package cutanswer1787test

// A detached handler that fails because its client left: the answer attempt
// logs nothing of its own.

import (
	"context"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
	"github.com/goceleris/celeris/middleware/recovery"
)

// records collects what was logged.
type records struct {
	mu   sync.Mutex
	msgs []string
}

func (r *records) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.msgs = append(r.msgs, string(p))
	return len(p), nil
}

// loud are the records at Warn or above, and everything a plain log.Logger
// wrote (net/http's ErrorLog).
func (r *records) loud() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, m := range r.msgs {
		if strings.Contains(m, "level=DEBUG") || strings.Contains(m, "level=INFO") {
			continue
		}
		if i := strings.Index(m, " stack="); i > 0 {
			m = m[:i]
		}
		out = append(out, m)
	}
	return out
}

// gone runs one request whose client leaves while the detached handler waits,
// and returns what was logged, the handler's own recovery included.
func gone(t *testing.T, cl cell, proto, kind string, detach bool) []string {
	t.Helper()
	logs := &records{}
	logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	oldDefault, oldOut, oldFlags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(logger)
	log.SetOutput(logs)
	defer func() {
		slog.SetDefault(oldDefault)
		log.SetOutput(oldOut)
		log.SetFlags(oldFlags)
	}()

	entered := make(chan struct{})
	left := make(chan struct{})
	var srv *celeris.Server
	r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
		s := celeris.New(celeris.Config{Engine: cl.engine, Addr: addr, ShutdownTimeout: 2 * time.Second, Logger: logger})
		srv = s
		routes := s.Any("/gone", recovery.New(recovery.Config{Logger: logger}), func(c *celeris.Context) error {
			if detach {
				done := c.Detach()
				defer done()
			}
			close(entered)
			<-left
			// The engine hears of the close on its own.
			time.Sleep(200 * time.Millisecond)
			if kind == "panic" {
				panic("kaboom")
			}
			return fmt.Errorf("client gone: %w", io.ErrClosedPipe)
		})
		for _, route := range routes {
			route.Async()
		}
		return s
	}, nativetest.Options[*celeris.Server]{})

	conn, err := net.DialTimeout("tcp", r.Addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	var h2cancel context.CancelFunc = func() {}
	if proto == "h1" {
		_, _ = io.WriteString(conn, "GET /gone HTTP/1.1\r\nHost: x\r\n\r\n")
	} else {
		_ = conn.Close()
		var p http.Protocols
		p.SetUnencryptedHTTP2(true)
		tr := &http.Transport{Protocols: &p}
		ctx, cancel := context.WithCancel(context.Background())
		req, _ := http.NewRequestWithContext(ctx, "GET", "http://"+r.Addr+"/gone", nil)
		over := make(chan struct{})
		go func() {
			defer close(over)
			if resp, err := tr.RoundTrip(req); err == nil {
				_ = resp.Body.Close()
			}
		}()
		h2cancel = func() {
			cancel()
			<-over
			tr.CloseIdleConnections()
		}
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the handler did not run")
	}
	h2cancel()
	if proto == "h1" {
		_ = conn.Close()
	}
	close(left)
	waitRecorded(t, srv, 1, 0)
	// The std engine ends the response after the request is recorded.
	time.Sleep(200 * time.Millisecond)
	return logs.loud()
}

// TestDetachedFailureClientGone: a detached failure after the client left logs
// what the same failure without Detach logs, and no more.
func TestDetachedFailureClientGone(t *testing.T) {
	for _, cl := range cells(t) {
		for _, proto := range protocols {
			for _, kind := range []string{"err", "panic"} {
				t.Run(cl.name+"/"+proto+"/"+kind, func(t *testing.T) {
					plain := gone(t, cl, proto, kind, false)
					detached := gone(t, cl, proto, kind, true)
					if len(detached) > len(plain) {
						t.Errorf("detached logged %d records, without Detach %d:\n%q\n%q", len(detached), len(plain), detached, plain)
					}
					t.Logf("without Detach: %q\ndetached: %q", plain, detached)
				})
			}
		}
	}
}
