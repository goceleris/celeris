package websocket

import (
	"context"
	"fmt"
	"io"
	"net"
	"sync"
	"testing"
)

// loopbackConns returns n server-side *Conn over loopback TCP, each peer
// drained by a goroutine, so a write costs a real write(2) and a reader
// wake-up as it does on a server with remote subscribers. The cleanup closes
// everything.
func loopbackConns(tb testing.TB, n int) []*Conn {
	tb.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	var (
		conns   = make([]*Conn, 0, n)
		clients = make([]net.Conn, 0, n)
		wg      sync.WaitGroup
	)
	for range n {
		cli, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			tb.Fatal(err)
		}
		srv, err := ln.Accept()
		if err != nil {
			tb.Fatal(err)
		}
		clients = append(clients, cli)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(io.Discard, cli)
		}()
		ctx, cancel := context.WithCancel(context.Background())
		conns = append(conns, newConn(ctx, cancel, srv, 1024, 1024))
	}
	tb.Cleanup(func() {
		for _, c := range conns {
			_ = c.Close()
		}
		for _, c := range clients {
			_ = c.Close()
		}
		wg.Wait()
	})
	return conns
}

// BenchmarkHubBroadcastLoopback measures Hub.BroadcastPrepared over loopback
// TCP at the hub sizes that matter for the dispatch form. It uses only the
// public Hub API, so the same file runs against another revision of the Hub:
// build one test binary per revision and alternate them round by round
// (-count 1 per invocation), which is how two revisions are compared on a
// busy machine.
//
//	go test -c -o rev.test ./middleware/websocket
//	./rev.test -test.run '^$' -test.bench HubBroadcastLoopback -test.benchtime 100ms
func BenchmarkHubBroadcastLoopback(b *testing.B) {
	pm, err := NewPreparedMessage(OpBinary, make([]byte, 128))
	if err != nil {
		b.Fatal(err)
	}
	for _, n := range []int{8, 32, 128, 256, 512, 1024} {
		b.Run(fmt.Sprintf("conns=%d", n), func(b *testing.B) {
			h := NewHub(HubConfig{})
			defer h.Close()
			for _, c := range loopbackConns(b, n) {
				h.Register(c)
			}
			b.ReportAllocs()
			for b.Loop() {
				if got, err := h.BroadcastPrepared(pm); err != nil || got != n {
					b.Fatalf("delivered %d of %d, err %v", got, n, err)
				}
			}
		})
	}
}
