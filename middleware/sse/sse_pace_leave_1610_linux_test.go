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

// celeris#1610: peers that leave while a paced blocking-mode Client waits for
// room, on io_uring and on epoll. Every Send of a paced Client first asks the
// engine how much of the response is unsent (StreamWriter.Unsent), from the
// stream's goroutine, under the conn's detachMu. On io_uring the close that the
// peer's FIN starts flushed what the stream had queued after it had released
// that lock, and the flush's swap of writeBuf into sendBuf raced the next ask
// (the race detector caught it in TestClientDisconnectCancelsStream). Run it
// with -race: the detector is the assertion of the race; the test itself
// checks that every stream ends once its peer has gone.
//
// The race needs the peer's FIN to reach the worker while the stream has bytes
// in writeBuf and no SEND in flight: after an inline write the socket took
// only part of (its receive buffer is small and the peer reads slowly), before
// the worker has flushed the rest. Only the worker decides when that is, so
// the window is hit by chance: many streams, each ending at a random point of
// its wait-and-write cycle. internal/engine/iouring's
// TestUnsentOrderedWithTheCloseFlush1610 builds the state itself and fails
// every run without the fix. epoll's close flushes nothing after it releases
// detachMu, so its row is the control: green before the fix and after.
func TestPacedStreamPeerLeaves1610(t *testing.T) {
	const (
		streams = 32
		event   = 2 << 10 // one event's payload
	)
	for _, eng := range []celeris.EngineType{celeris.IOUring, celeris.Epoll} {
		for _, async := range []bool{false, true} {
			name := eng.String() + "/sync"
			if async {
				name = eng.String() + "/async"
			}
			t.Run(name, func(t *testing.T) {
				// Small marks: the stream waits for room after a few events.
				sse.SetPace(t, 16<<10, 4<<10)
				var started, ended atomic.Int32
				var sends atomic.Int64
				body := strings.Repeat("y", event)
				addr, _, _ := paceServer(t, celeris.Config{Engine: eng, AsyncHandlers: async}, func(s *celeris.Server) {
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
				var wg sync.WaitGroup
				for i := range streams {
					wg.Add(1)
					go func() {
						defer wg.Done()
						leaveWhileWaiting1610(t, addr, time.Duration(10+rand.IntN(90))*time.Millisecond, i)
					}()
				}
				wg.Wait()
				for dl := time.Now().Add(15 * time.Second); ended.Load() < started.Load(); {
					if time.Now().After(dl) {
						t.Fatalf("%d of %d streams still run 15s after their peers left", started.Load()-ended.Load(), started.Load())
					}
					time.Sleep(10 * time.Millisecond)
				}
				if got := started.Load(); got != streams {
					t.Fatalf("started %d streams, want %d", got, streams)
				}
				t.Logf("celeris1610 %s: %d streams ended after their peers left, %d events sent", name, streams, sends.Load())
			})
		}
	}
}

// leaveWhileWaiting1610 opens /events with a 4 KiB receive buffer (set before
// connect), reads slowly for about stay, so that the stream fills the socket,
// waits for room and writes again, then half-closes (FIN, whatever it has not
// read) and drains what the server still sends until it closes.
func leaveWhileWaiting1610(t *testing.T, addr string, stay time.Duration, i int) {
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
	buf := make([]byte, 1024)
	for end := time.Now().Add(stay); time.Now().Before(end); {
		if _, err := br.Read(buf); err != nil {
			t.Errorf("stream %d: read before leaving: %v", i, err)
			return
		}
		time.Sleep(200 * time.Microsecond)
	}
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Errorf("stream %d: FIN: %v", i, err)
		return
	}
	if _, err := io.Copy(io.Discard, br); err != nil {
		t.Errorf("stream %d: the server did not end the stream after the FIN: %v", i, err)
	}
}
