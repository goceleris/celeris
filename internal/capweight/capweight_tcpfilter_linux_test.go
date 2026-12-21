//go:build linux

package capweight

import (
	"testing"

	"golang.org/x/sys/unix"
)

// TestCapWeightKernelSocketFilterOnTCP records what this kernel answers to a
// classic socket filter (SO_ATTACH_FILTER) on a TCP socket, which the first
// design of the steering test used to drop a client's SYN-ACK. Docker
// Desktop's kernel (7.0.14-linuxkit) answers EPERM to root without
// CAP_NET_ADMIN for TCP, and accepts the same filter on a UDP or a unix
// socket; the steering test therefore does not use it. It only logs: no
// answer fails it.
func TestCapWeightKernelSocketFilterOnTCP(t *testing.T) {
	prog := []unix.SockFilter{{Code: unix.BPF_RET | unix.BPF_K, K: 0}}
	for _, c := range []struct {
		name     string
		dom, typ int
	}{{"tcp4", unix.AF_INET, unix.SOCK_STREAM}, {"udp4", unix.AF_INET, unix.SOCK_DGRAM}, {"unix", unix.AF_UNIX, unix.SOCK_STREAM}} {
		fd, err := unix.Socket(c.dom, c.typ, 0)
		if err != nil {
			t.Fatal(err)
		}
		fp := unix.SockFprog{Len: 1, Filter: &prog[0]}
		t.Logf("%s: SO_ATTACH_FILTER: %v", c.name, unix.SetsockoptSockFprog(fd, unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &fp))
		_ = unix.Close(fd)
	}
}
