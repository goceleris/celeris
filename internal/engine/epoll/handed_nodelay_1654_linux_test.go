//go:build linux

package epoll

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/goceleris/celeris/internal/engine"
	"github.com/goceleris/celeris/internal/resource"
)

// serverEnd1654 finds, among this process's descriptors, the server end of
// the loopback connection c: the stream socket whose peer is c's local address
// and whose own address is c's remote one.
func serverEnd1654(t *testing.T, c net.Conn) int {
	t.Helper()
	local := c.LocalAddr().(*net.TCPAddr)
	remote := c.RemoteAddr().(*net.TCPAddr)
	match := func(sa unix.Sockaddr, a *net.TCPAddr) bool {
		s4, ok := sa.(*unix.SockaddrInet4)
		return ok && s4.Port == a.Port && net.IP(s4.Addr[:]).Equal(a.IP)
	}
	for fd := 3; fd < 4096; fd++ {
		if v, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE); err != nil || v != unix.SOCK_STREAM {
			continue
		}
		peer, err := unix.Getpeername(fd)
		if err != nil || !match(peer, local) {
			continue
		}
		own, err := unix.Getsockname(fd)
		if err != nil || !match(own, remote) {
			continue
		}
		return fd
	}
	t.Fatalf("no server end found for %v -> %v", local, remote)
	return -1
}

func get1654(t *testing.T, c net.Conn) {
	t.Helper()
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, "GET / HTTP/1.1\r\nHost: x\r\n\r\n"); err != nil {
		t.Fatalf("write: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("response: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
}

// TestDrainedConnectionHasNoDelay1654 (read of #1656, N1): a connection queued
// on a listener handed to the engine before Listen is drained by
// portcheck.TakeOver and served as an accepted one. The epoll engine's
// per-accept options leave TCP_NODELAY out (an accepted socket inherits it
// from the engine's listen socket), and a net.Listen socket has none, so the
// drained connection must get it from admitHanded. A connection accepted on
// the engine's sockets after the start is the control.
func TestDrainedConnectionHasNoDelay1654(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	queued, err := net.DialTimeout("tcp4", addr, 2*time.Second) // queued on ln before Listen
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = queued.Close() }()

	e, err := New(resource.Config{
		Listener:  ln,
		Protocol:  engine.HTTP1,
		Resources: resource.Resources{Workers: 2},
	}, okHandler658{})
	if err != nil {
		t.Fatalf("epoll engine: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- e.Listen(ctx) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Logf("Listen returned %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("Listen did not return after cancel")
		}
	}()
	for dl := time.Now().Add(15 * time.Second); e.Addr() == nil; time.Sleep(5 * time.Millisecond) {
		select {
		case err := <-done:
			t.Fatalf("Listen returned before binding: %v", err)
		default:
		}
		if time.Now().After(dl) {
			t.Fatal("the engine did not bind")
		}
	}

	get1654(t, queued) // answered: the drained connection is admitted
	if v, err := unix.GetsockoptInt(serverEnd1654(t, queued), unix.IPPROTO_TCP, unix.TCP_NODELAY); err != nil || v != 1 {
		t.Errorf("drained connection: TCP_NODELAY %d, %v; want 1", v, err)
	}

	fresh, err := net.DialTimeout("tcp4", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = fresh.Close() }()
	get1654(t, fresh)
	if v, err := unix.GetsockoptInt(serverEnd1654(t, fresh), unix.IPPROTO_TCP, unix.TCP_NODELAY); err != nil || v != 1 {
		t.Errorf("connection accepted after the start (control): TCP_NODELAY %d, %v; want 1", v, err)
	}
}
