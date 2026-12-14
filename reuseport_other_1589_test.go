//go:build !linux

package celeris

import (
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

// celeris#1589 outside Linux: a server with Config.ReusePort fails to start
// with an error that says the option is Linux-only (never ignored silently),
// and a taken address is refused with an error that matches ErrAddrInUse.
func TestReusePortRefusedOutsideLinux1589(t *testing.T) {
	s := New(Config{Engine: Std, Addr: "127.0.0.1:0", ReusePort: true})
	done := make(chan error, 1)
	go func() { done <- s.Start() }()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "supported on Linux only") {
			t.Fatalf("Start with ReusePort = %v, want the Linux-only error", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start with ReusePort did not fail")
	}
}

func TestStdRefusalMatchesErrAddrInUseOutsideLinux1589(t *testing.T) {
	owner, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner.Close() }()
	s := New(Config{Engine: Std, Addr: owner.Addr().String()})
	done := make(chan error, 1)
	go func() { done <- s.Start() }()
	select {
	case err := <-done:
		if !errors.Is(err, ErrAddrInUse) {
			t.Fatalf("Start on a taken address = %v, want ErrAddrInUse", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Start on a taken address did not fail")
	}
}
