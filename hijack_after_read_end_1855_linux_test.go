//go:build linux

package celeris_test

import (
	"bytes"
	"io"
	"net"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// celeris#1855: the client's FIN is there first, then the handler calls Hijack.
// The connection is the application's from then on: the engine writes not one
// byte to it and closes nothing by its descriptor number, which the kernel
// hands to whoever opens something next. A read end now leaves a connection
// with a request still to be served to that request's goroutine, so it can
// meet a Hijack it did not before.

// pairs1855 are socket pairs opened right after Hijack returned, so that one of
// them takes the number the engine's descriptor had. Whatever is still written
// to that number, or closed by it, lands on them.
type pairs1855 [16][2]int

func (p *pairs1855) open() error {
	for i := range p {
		fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM|syscall.SOCK_NONBLOCK|syscall.SOCK_CLOEXEC, 0)
		if err != nil {
			return err
		}
		p[i] = fds
	}
	return nil
}

// untouched fails the test unless every end is open, has nothing to read and
// has not seen its peer end.
func (p *pairs1855) untouched(t *testing.T) {
	t.Helper()
	var buf [64]byte
	for i := range p {
		for _, fd := range p[i] {
			n, err := syscall.Read(fd, buf[:])
			if err != syscall.EAGAIN {
				t.Errorf("descriptor %d, reissued after Hijack: read %d bytes (%q), %v; the engine wrote to it or closed it",
					fd, n, buf[:max(n, 0)], err)
				return
			}
		}
	}
}

func (p *pairs1855) close() {
	for i := range p {
		_ = syscall.Close(p[i][0])
		_ = syscall.Close(p[i][1])
	}
}

func TestHijackAfterReadEndLeavesTheConnectionAlone1855(t *testing.T) {
	// io_uring with AsyncHandlers refuses Hijack (celeris#539), so it has no
	// async cell here. Adaptive runs on epoll.
	cells := []cell1768{
		{"epoll-sync", celeris.Epoll, false}, {"epoll-async", celeris.Epoll, true},
		{"iouring-sync", celeris.IOUring, false},
		{"adaptive-sync", celeris.Adaptive, false}, {"adaptive-async", celeris.Adaptive, true},
	}
	for _, c := range cells {
		// fin-behind-a-request: an earlier request is still being served
		// when the hijacking one and the FIN arrive, so the read end is
		// seen, and left to the goroutine, before Hijack is called. Only a
		// dispatch goroutine can be in that state.
		for _, when := range []string{"fin-with-the-request", "fin-while-the-handler-runs", "fin-behind-a-request"} {
			if when == "fin-behind-a-request" && !c.async {
				continue
			}
			t.Run(c.name+"/"+when, func(t *testing.T) { hijackAfterReadEnd1855(t, c, when) })
		}
	}
}

func hijackAfterReadEnd1855(t *testing.T, c cell1768, when string) {
	var pairs pairs1855
	entered, firstEntered := make(chan struct{}, 1), make(chan struct{}, 1)
	gate, firstGate := make(chan struct{}), make(chan struct{})
	release := make(chan struct{})
	openGate := sync.OnceFunc(func() { close(gate) })
	openFirst := sync.OnceFunc(func() { close(firstGate) })
	free := sync.OnceFunc(func() { close(release) })
	hijacked := make(chan error, 1)
	var writer sync.WaitGroup

	_, addr := start1768(t, c, celeris.Config{}, func(s *celeris.Server) {
		g := s.Group("")
		if c.async {
			g.Async()
		}
		g.GET("/first", func(cx *celeris.Context) error {
			firstEntered <- struct{}{}
			<-firstGate
			return cx.String(200, "first")
		})
		g.GET("/hj", func(cx *celeris.Context) error {
			entered <- struct{}{}
			<-gate
			nc, err := cx.Hijack()
			if err == nil {
				err = pairs.open()
			}
			hijacked <- err
			if err != nil {
				return err
			}
			writer.Add(1)
			go func() {
				defer writer.Done()
				_, _ = nc.Write([]byte("mine"))
				<-release
				_ = nc.Close()
			}()
			return nil
		})
	})
	t.Cleanup(func() { openFirst(); openGate(); free(); writer.Wait() }) // before the server's own

	conn := dial1768(t, addr)
	const hj = "GET /hj HTTP/1.1\r\nHost: x\r\n\r\n"
	await := func(ch <-chan struct{}) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatal("the handler did not start")
		}
	}
	switch when {
	case "fin-with-the-request":
		send1768(t, conn, hj)
		halfClose1855(t, conn)
		await(entered)
	case "fin-while-the-handler-runs":
		send1768(t, conn, hj)
		await(entered)
		halfClose1855(t, conn)
	case "fin-behind-a-request":
		send1768(t, conn, "GET /first HTTP/1.1\r\nHost: x\r\n\r\n")
		await(firstEntered)
		send1768(t, conn, hj)
		halfClose1855(t, conn)
	}
	time.Sleep(wait1855) // the FIN is at the server, and read where a loop is free
	openFirst()
	openGate()
	select {
	case err := <-hijacked:
		if err != nil {
			t.Fatalf("Hijack: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the request was not served: Hijack never ran")
	}
	defer pairs.close()

	// The client gets what was owed before the Hijack, then the hijacker's
	// bytes, and then nothing: the connection stays open while it is held.
	var got []byte
	buf := make([]byte, 4096)
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	for !bytes.HasSuffix(got, []byte("mine")) {
		n, err := conn.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			t.Fatalf("after %q: %v; want the hijacker's bytes", got, err)
		}
	}
	if owed := bytes.Contains(got, []byte("first")); owed != (when == "fin-behind-a-request") {
		t.Errorf("got %q: the earlier response's presence is wrong", got)
	}
	if when != "fin-behind-a-request" && string(got) != "mine" {
		t.Errorf("got %q, want only the hijacker's bytes", got)
	}
	_ = conn.SetReadDeadline(time.Now().Add(700 * time.Millisecond))
	n, err := conn.Read(buf)
	if ne, ok := err.(net.Error); n != 0 || !ok || !ne.Timeout() {
		t.Errorf("while the hijacker holds the connection the client read %q, %v; want nothing", buf[:n], err)
	}
	pairs.untouched(t)
	free()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if rest, err := io.ReadAll(conn); err != nil || len(rest) != 0 {
		t.Errorf("after the hijacker closed: %q, %v; want the end", rest, err)
	}
}
