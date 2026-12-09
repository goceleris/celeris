//go:build linux

package sse_test

import (
	"bufio"
	"io"
	"math/rand/v2"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
)

// celeris#1610: peers that leave a paced blocking-mode Client, which waits for
// room whenever its peer pauses, on io_uring and on epoll. Every Send of a
// paced Client first asks the engine how much of the response is unsent
// (StreamWriter.Unsent), from the stream's goroutine, under the conn's
// detachMu. On io_uring the close that the peer's leaving starts flushed what
// the stream had queued after it had released that lock, and the flush's swap
// of writeBuf into sendBuf raced the next ask (the race detector caught it in
// TestClientDisconnectCancelsStream/default/io_uring/sync). Run it with -race:
// the detector is the assertion of the race; the test itself checks that every
// stream ends once its peer has gone.
//
// The race needs bytes in writeBuf and no SEND in flight when the worker closes
// the conn. A stream that writes while its peer resets the connection gives
// that: the stream's inline write fails (ECONNRESET), its bytes stay queued for
// the worker, and the worker's next completion is the recv that reports the
// reset. So half the peers leave with an RST (SO_LINGER 0) and half with a FIN
// (shutdown of their write side, the recv-EOF branch of the same close), each
// at a random point of a cycle of reading and pausing that makes the stream
// wait for room and write again. Only the worker decides when its completions
// run, so the window is hit by chance across the streams, not every run;
// internal/engine/iouring's TestUnsentOrderedWithTheCloseFlush1610 builds the
// state itself and fails without the fix in nearly every run (41 of 42
// processes under -race, Docker linux/arm64). epoll's close flushes
// nothing after it releases detachMu, so its rows are the control: green
// before the fix and after.
func TestPacedStreamPeerLeaves1610(t *testing.T) {
	const (
		streams = 32
		rounds  = 8
		event   = 1 << 10 // one event's payload
	)
	for _, eng := range []celeris.EngineType{celeris.IOUring, celeris.Epoll} {
		for _, async := range []bool{false, true} {
			name := eng.String() + "/sync"
			if async {
				name = eng.String() + "/async"
			}
			t.Run(name, func(t *testing.T) {
				// Small marks: a pause of the peer makes the stream wait.
				sse.SetPace(t, 16<<10, 4<<10)
				var started, ended atomic.Int32
				var sends atomic.Int64
				body := strings.Repeat("y", event)
				cfg := celeris.Config{Engine: eng, AsyncHandlers: async}
				addr, _, _ := paceServer(t, cfg, func(s *celeris.Server) {
					s.GET("/events", sse.New(sse.Config{HeartbeatInterval: -1, Handler: func(c *sse.Client) {
						started.Add(1)
						defer ended.Add(1)
						for {
							if err := c.Send(sse.Event{Data: body}); err != nil {
								return
							}
							sends.Add(1)
						}
					}}))
				})
				for round := range rounds {
					var wg sync.WaitGroup
					for i := range streams {
						wg.Add(1)
						go func() {
							defer wg.Done()
							leaveWhileWaiting1610(t, addr, time.Duration(5+rand.IntN(45))*time.Millisecond, i%2 == 0, i)
						}()
					}
					wg.Wait()
					for dl := time.Now().Add(15 * time.Second); ended.Load() < started.Load(); {
						if time.Now().After(dl) {
							t.Fatalf("round %d: %d of %d streams still run 15s after their peers left", round, started.Load()-ended.Load(), started.Load())
						}
						time.Sleep(10 * time.Millisecond)
					}
				}
				if got := started.Load(); got != streams*rounds {
					t.Fatalf("started %d streams, want %d", got, streams*rounds)
				}
				t.Logf("celeris1610 %s: %d streams ended after their peers left, %d events sent", name, streams*rounds, sends.Load())
			})
		}
	}
}

// leaveWhileWaiting1610 opens /events with a 4 KiB receive buffer (set before
// connect) and, for about stay, reads for a while and pauses for a while, so
// that the stream writes, fills the socket and waits for room in turn. Then it
// leaves at a random instant: with an RST (rst: SO_LINGER 0 and Close) or with
// a FIN (CloseWrite), after which it reads what the server still sends until
// the server closes.
func leaveWhileWaiting1610(t *testing.T, addr string, stay time.Duration, rst bool, i int) {
	d := net.Dialer{Timeout: 2 * time.Second, Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		if err := c.Control(func(fd uintptr) {
			serr = unix.SetsockoptInt(int(fd), unix.SOL_SOCKET, unix.SO_RCVBUF, 4096)
		}); err != nil {
			return err
		}
		return serr
	}}
	c, err := d.Dial("tcp", addr)
	if err != nil {
		t.Errorf("stream %d: dial: %v", i, err)
		return
	}
	tc := c.(*net.TCPConn)
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	if _, err := c.Write([]byte("GET /events HTTP/1.1\r\nHost: " + addr + "\r\nAccept: text/event-stream\r\n\r\n")); err != nil {
		t.Errorf("stream %d: request: %v", i, err)
		return
	}
	br := bufio.NewReaderSize(c, 4096)
	status, err := br.ReadString('\n')
	if err != nil || !strings.HasPrefix(status, "HTTP/1.1 200") {
		t.Errorf("stream %d: status %q, %v", i, strings.TrimSpace(status), err)
		return
	}
	buf := make([]byte, 4096)
	for end := time.Now().Add(stay); time.Now().Before(end); {
		for read := time.Now().Add(time.Duration(rand.IntN(2000)) * time.Microsecond); time.Now().Before(read); {
			if _, err := br.Read(buf); err != nil {
				t.Errorf("stream %d: read before leaving: %v", i, err)
				return
			}
		}
		time.Sleep(time.Duration(rand.IntN(1000)) * time.Microsecond) // the stream waits for room
	}
	time.Sleep(time.Duration(rand.IntN(300)) * time.Microsecond)
	if rst {
		_ = tc.SetLinger(0)
		_ = c.Close()
		return
	}
	if err := tc.CloseWrite(); err != nil {
		t.Errorf("stream %d: FIN: %v", i, err)
		return
	}
	if _, err := io.Copy(io.Discard, br); err != nil {
		t.Errorf("stream %d: the server did not end the stream after the FIN: %v", i, err)
	}
}
