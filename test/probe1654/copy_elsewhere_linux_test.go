//go:build linux

package probe1654

// TestCopyElsewhere1654 answers celeris#1654 (iii): when the handed socket is
// also open in ANOTHER process (the case celeris#1589 refuses), can the engine
// still tell, in each form of the hand-over?
//
// For two cases, "copy" (a child process holds a duplicate of the handed
// socket) and "nocopy", it records what the engine could observe:
//
//   - keep form: SO_REUSEPORT set on h and a loop socket listening beside it,
//     h still open. Observed: the bind verdicts and /proc/net/tcp's LISTEN
//     entries on the port (inode and the sock refcount column).
//   - close form: then SO_REUSEPORT is cleared on h again and h is closed.
//     Observed: the same, so a copy that keeps the socket alive shows.
//
// The two cases are compared line by line in the log.

import (
	"bufio"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// listeners returns the LISTEN entries of /proc/net/tcp on port as
// "inode=N ref=N" strings, in file order.
func listeners(port int) []string {
	f, err := os.Open("/proc/net/tcp")
	if err != nil {
		return []string{"unreadable: " + err.Error()}
	}
	defer f.Close()
	var out []string
	sc := bufio.NewScanner(f)
	sc.Scan() // header
	want := fmt.Sprintf(":%04X", port)
	for sc.Scan() {
		fs := strings.Fields(sc.Text())
		if len(fs) < 12 || fs[3] != "0A" || !strings.HasSuffix(fs[1], want) {
			continue
		}
		out = append(out, "inode="+fs[9]+" ref="+fs[10])
	}
	return out
}

func inodeOf(ln net.Listener) string {
	rc, _ := ln.(*net.TCPListener).SyscallConn()
	var st syscall.Stat_t
	_ = rc.Control(func(fd uintptr) { _ = syscall.Fstat(int(fd), &st) })
	return strconv.FormatUint(st.Ino, 10)
}

func setReusePortTo(ln net.Listener, v int) error {
	rc, err := ln.(*net.TCPListener).SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	_ = rc.Control(func(fd uintptr) { serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, soReusePort, v) })
	return serr
}

func copyCase(t *testing.T, withCopy bool) {
	name := "nocopy"
	if withCopy {
		name = "copy"
	}
	h, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := h.Addr().(*net.TCPAddr).Port
	hInode := inodeOf(h)
	if withCopy {
		f, err := h.(*net.TCPListener).File()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command("sleep", "30")
		cmd.ExtraFiles = []*os.File{f}
		if err := cmd.Start(); err != nil {
			t.Skipf("cannot start a child holding the socket: %v", err)
		}
		f.Close() // the child's copy is the only other reference now
		defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	}
	log := func(step string) {
		t.Logf("PROBE1654 COPY case=%s step=%s h-inode=%s listeners=%v third-bind(SO_REUSEADDR)=%s joiner(SO_REUSEADDR+SO_REUSEPORT)=%s",
			name, step, hInode, listeners(port), bindVerdict(port, true, false), bindVerdict(port, true, true))
	}
	log("0-h-listening")

	if err := setReusePort(h); err != nil {
		t.Fatalf("set SO_REUSEPORT: %v", err)
	}
	loop, err := loopListener(port)
	if err != nil {
		t.Fatalf("loop socket beside h: %v", err)
	}
	defer loop.Close()
	log("1-keep-form(h+loop-socket)")

	err = setReusePortTo(h, 0)
	t.Logf("PROBE1654 COPY case=%s clear-SO_REUSEPORT-on-h-in-group=%s", name, errString(err))
	log("2-h-SO_REUSEPORT-cleared")
	_ = h.Close()
	log("3-close-form(h-closed)")
}

func TestCopyElsewhere1654(t *testing.T) {
	t.Run("nocopy", func(t *testing.T) { copyCase(t, false) })
	t.Run("copy", func(t *testing.T) { copyCase(t, true) })
}
