package logger

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
	"github.com/goceleris/celeris/middleware/recovery"
)

type statusSink struct {
	mu   sync.Mutex
	seen map[string]int64
	clf  map[string]string
}

func (s *statusSink) Enabled(context.Context, slog.Level) bool { return true }
func (s *statusSink) WithAttrs([]slog.Attr) slog.Handler       { return s }
func (s *statusSink) WithGroup(string) slog.Handler            { return s }
func (s *statusSink) Handle(_ context.Context, r slog.Record) error {
	var path, clf string
	var status int64 = -1
	r.Attrs(func(a slog.Attr) bool {
		switch a.Key {
		case "path":
			path = a.Value.String()
		case "status":
			status = a.Value.Int64()
		case "clf":
			clf = a.Value.String()
		}
		return true
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	if path != "" && status >= 0 {
		s.seen[path] = status
	}
	if f := strings.Fields(clf); len(f) > 6 {
		s.clf[f[6]] = clf
	}
	return nil
}

// waitLogged waits until both loggers have recorded path. The deadline only
// ends a failing run.
func waitLogged(sink, clfSink *statusSink, path string) {
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		sink.mu.Lock()
		_, a := sink.seen[path]
		sink.mu.Unlock()
		clfSink.mu.Lock()
		_, b := clfSink.clf[path]
		clfSink.mu.Unlock()
		if a && b {
			return
		}
	}
}

// A request whose handler returned an error is logged with the status it is
// answered with, not with the 200 the Context held when the chain returned.
func TestRecordedStatusAfterAnError(t *testing.T) {
	cases := []struct {
		name string
		h    celeris.HandlerFunc
		want int
	}{
		{"error", func(*celeris.Context) error { return errors.New("boom") }, 500},
		{"http404", func(*celeris.Context) error { return celeris.NewHTTPError(404, "nope") }, 404},
		{"wrapped404", func(*celeris.Context) error { return fmt.Errorf("w: %w", celeris.NewHTTPError(404, "nope")) }, 404},
		{"emptybody", func(*celeris.Context) error { return celeris.ErrEmptyBody }, 400},
		{"panic", func(*celeris.Context) error { panic("boom") }, 500},
		// A status outside 100 to 999 is answered 500, and recorded so.
		{"code0", func(*celeris.Context) error { return celeris.NewHTTPError(0, "x") }, 500},
		{"code50", func(*celeris.Context) error { return celeris.NewHTTPError(50, "x") }, 500},
		{"code1000", func(*celeris.Context) error { return celeris.NewHTTPError(1000, "x") }, 500},
		{"unused-writer", func(c *celeris.Context) error {
			c.StreamWriter()
			return celeris.NewHTTPError(401, "no")
		}, 401},
		{"ok", func(c *celeris.Context) error { return c.String(201, "made") }, 201},
		{"written", func(c *celeris.Context) error {
			if err := c.String(202, "written"); err != nil {
				return err
			}
			return errors.New("after the write")
		}, 202},
	}
	engines := []celeris.EngineType{celeris.Std}
	if runtime.GOOS == "linux" {
		engines = append(engines, celeris.Epoll)
	}
	for _, eng := range engines {
		t.Run(eng.String(), func(t *testing.T) {
			sink := &statusSink{seen: map[string]int64{}, clf: map[string]string{}}
			clfSink := &statusSink{seen: map[string]int64{}, clf: map[string]string{}}
			srv := nativetest.StartAddr(t, func(addr string) *celeris.Server {
				s := celeris.New(celeris.Config{Engine: eng, Addr: addr, ShutdownTimeout: 2 * time.Second})
				clfCfg := CLFConfig()
				clfCfg.Output = slog.New(clfSink)
				s.Use(New(Config{Output: slog.New(sink)}), New(clfCfg), recovery.New(recovery.Config{DisableLogStack: true}))
				for _, tc := range cases {
					s.GET("/plain/"+tc.name, tc.h).Async()
					s.GET("/detached/"+tc.name, func(c *celeris.Context) error {
						done := c.Detach()
						defer done()
						return tc.h(c)
					}).Async()
				}
				translate := func(c *celeris.Context) error {
					err := c.Next()
					if err != nil {
						if werr := c.String(403, "translated"); werr != nil {
							return werr
						}
					}
					return err
				}
				s.GET("/translated/error", translate, New(Config{Output: slog.New(slog.DiscardHandler)}),
					func(*celeris.Context) error { return errors.New("boom") }).Async()
				return s
			}, nativetest.Options[*celeris.Server]{})
			client := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			for _, mode := range []string{"plain", "detached", "translated"} {
				for _, tc := range cases {
					// One route: the error is answered 403 above the inner logger.
					if mode == "translated" {
						if tc.name != "error" {
							continue
						}
						tc.want = 403
					}
					// A detached request cannot use the Context's writers.
					if mode == "detached" && (tc.name == "ok" || tc.name == "written" || tc.name == "unused-writer") {
						continue
					}
					path := "/" + mode + "/" + tc.name
					resp, err := client.Get("http://" + srv.Addr + path)
					if err != nil {
						t.Fatalf("%s: %v", path, err)
					}
					_, _ = io.Copy(io.Discard, resp.Body)
					_ = resp.Body.Close()
					if resp.StatusCode != tc.want {
						t.Errorf("%s: answered %d, want %d", path, resp.StatusCode, tc.want)
					}
					// The record can follow the response: a handler that
					// writes is answered before the logger has run.
					waitLogged(sink, clfSink, path)
					sink.mu.Lock()
					got := sink.seen[path]
					sink.mu.Unlock()
					if got != int64(tc.want) {
						t.Errorf("%s: logged status %d, answered %d", path, got, resp.StatusCode)
					}
					clfSink.mu.Lock()
					line := clfSink.clf[path]
					clfSink.mu.Unlock()
					if !strings.Contains(line, fmt.Sprintf(`" %d `, tc.want)) {
						t.Errorf("%s: CLF line without status %d: %q", path, tc.want, line)
					}
				}
			}
		})
	}
}
