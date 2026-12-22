//go:build linux

package sse_test

import (
	"strings"
	"testing"
	"time"

	"golang.org/x/net/http2"

	"github.com/goceleris/celeris"
	celerisengine "github.com/goceleris/celeris/internal/engine"
	stdengine "github.com/goceleris/celeris/internal/engine/std"
	"github.com/goceleris/celeris/internal/probe"
	h2stream "github.com/goceleris/celeris/internal/protocol/h2/stream"
	"github.com/goceleris/celeris/middleware/sse"
)

// celeris#1759, round 7 item 3: the hold limit closes a Client that is still
// starting (Client.reserve: leaveStart(clientClosed), cancel) without a call of
// Client.Close, and the start then answers it with the headers, the retry line and
// the end. For a client that grants no window the retry line parks, and only the
// abort intent that reserve sets (abortWrite) bounds that wait: without it the
// stream, and the goroutine that runs it, are held for ever at WriteTimeout -1.
//
// These two cells live here, not in middleware/sse/internal/h2cclose1759test with
// the other h2c Close cells, because they lower the limit through SetHoldLimit
// (export_start_1595_test.go), which only this package's tests can call.
// Everything else is the helpers this package already has: startSSEServerCfg and
// dialH2NonReading884 (INITIAL_WINDOW_SIZE 0, reads until the response HEADERS and
// returns the connection). The bound is shortened through the two setters of the
// engines (stream and std), as the other h2c Close cells do; production is 2 s.
//
//   - stalled: the client grants nothing: the stream ends within the bound and the
//     margin (RST_STREAM on the native engines, an end on std). It FAILS without
//     the intent in reserve (reasoned from the code, not run): the retry line parks
//     with no abort bound and the read below times out;
//   - reading: the client grants 400 bytes every 60 ms: the retry line and
//     END_STREAM arrive, no RST_STREAM.
//
// Cost in this binary, from the code: per cell a server start (0.3 s rebind wait on
// the native engines, none on std), the 400 ms bound for the stalled one, 60 ms
// to 0.2 s for the reading one, and the 5 s read deadline only on failure: about
// 1.0 s and 0.7 s on epoll and 0.7 s and 0.4 s on std, about 2.8 s in all (about 4 s
// where io_uring is also there).
func TestH2CHoldLimitCloseWithARetryLine1759(t *testing.T) {
	const (
		bound     = 400 * time.Millisecond
		margin    = 1500 * time.Millisecond
		retryLine = "retry: 3000\n\n"
	)
	restoreStream := h2stream.SetAbortStallBoundForTest(bound)
	restoreStd := stdengine.SetAbortStallBoundForTest(bound)
	t.Cleanup(func() { restoreStd(); restoreStream() })

	type cell struct {
		name   string
		engine celeris.EngineType
	}
	var cells []cell
	hasURing := false
	for _, kind := range sseNativeEngineKinds(t) {
		if kind == celeris.IOUring {
			hasURing = true
		}
		cells = append(cells, cell{kind.String(), kind})
	}
	cells = append(cells, cell{"std", celeris.Std})
	if !hasURing {
		p := probe.Probe()
		reason := "io_uring tier=" + p.IOUringTier.String() + " kernel=" + p.KernelVersion + ": no io_uring cell on this runner"
		if p.IOUringTier >= celerisengine.High && !p.ProvidedBuffers {
			reason += " (no provided buffers)"
		}
		t.Run("io_uring", func(t *testing.T) { t.Skip(reason) })
	}
	for _, c := range cells {
		for _, mode := range []string{"stalled", "reading"} {
			t.Run(c.name+"/"+mode+"/wt-1", func(t *testing.T) {
				// The Client holds what OnConnect writes until the stream has started;
				// past the limit it is closed. 100 bytes is reached by one 200-byte
				// comment.
				sse.SetHoldLimit(t, 100)
				h := sse.New(sse.Config{
					HeartbeatInterval: -1,
					RetryInterval:     3000,
					OnConnect: func(_ *celeris.Context, client *sse.Client) error {
						_ = client.SendComment(strings.Repeat("x", 200)) // refused: past the limit
						return nil
					},
					Handler: func(*sse.Client) {},
				})
				addr, shutdown := startSSEServerCfg(t, celeris.Config{
					Engine:          c.engine,
					AsyncHandlers:   true,
					WriteTimeout:    -1,
					ShutdownTimeout: 2 * time.Second,
				}, true, h)
				defer shutdown()

				conn := dialH2NonReading884(t, addr, 0) // window 0; returns after the response HEADERS
				fr := http2.NewFramer(conn, conn)
				if mode == "reading" {
					fw := http2.NewFramer(conn, nil)
					stop := make(chan struct{})
					defer close(stop)
					go func() {
						tk := time.NewTicker(60 * time.Millisecond)
						defer tk.Stop()
						for {
							_ = fw.WriteWindowUpdate(1, 400)
							select {
							case <-stop:
								return
							case <-tk.C:
							}
						}
					}()
				}
				t0 := time.Now()
				_ = conn.SetReadDeadline(t0.Add(5 * time.Second))
				var data []byte
				for {
					f, err := fr.ReadFrame()
					if err != nil {
						t.Fatalf("no end of the stream within 5 s (%v): a Close by the hold limit with a client that grants nothing holds the stream (celeris#1759)", err)
					}
					switch f := f.(type) {
					case *http2.SettingsFrame:
						if !f.IsAck() {
							_ = fr.WriteSettingsAck()
						}
						continue
					case *http2.DataFrame:
						if f.StreamID == 1 {
							data = append(data, f.Data()...)
							if f.StreamEnded() {
								goto ended
							}
						}
					case *http2.RSTStreamFrame:
						if f.StreamID == 1 {
							if mode == "reading" {
								t.Fatalf("RST_STREAM(%v) for a client that reads: want the retry line and END_STREAM", f.ErrCode)
							}
							if c.engine != celeris.Std && f.ErrCode != http2.ErrCodeCancel {
								t.Errorf("RST_STREAM(%v), want CANCEL from the abort", f.ErrCode)
							}
							if took := time.Since(t0); took > bound+margin {
								t.Errorf("the stream ended %v after the response began, want within %v", took, bound+margin)
							}
							return
						}
					}
				}
			ended:
				if mode == "stalled" {
					t.Fatalf("END_STREAM with %q for a client that granted nothing: want the stream cut", data)
				}
				if string(data) != retryLine {
					t.Errorf("received %q, want %q then END_STREAM", data, retryLine)
				}
			})
		}
	}
}
