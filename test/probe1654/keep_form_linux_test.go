//go:build linux

package probe1654

// TestKeepForm1654 is the condition of celeris#1654's form K (bot
// msg_d11ec623bb80): the handed socket h is KEPT. SO_REUSEPORT is set on it,
// its descriptor is duplicated, accepting starts on the duplicate, and the
// original is closed, so the socket itself is never closed. Then a loop socket
// binds and listens beside it. A client opens a connection every 2 ms
// throughout; nobody accepts on h before the hand-over, as with
// StartWithListener.
//
//   - K1: no copy of h anywhere else.
//   - K2: an idle copy held by another process of the same user (a child
//     "sleep" that got it through ExtraFiles before step 0).
//   - K3: an idle copy held by a process of ANOTHER user ("nobody", started
//     with sudo -n), the systemd socket-activation shape. sudo closes inherited
//     descriptors, so the copy is passed over a unix socket (SCM_RIGHTS) to
//     this test binary re-run as that user (TestHolderChild1654).
//
// Judged in every case: every connection of every phase is answered by this
// process ("1" or "2"): no reset, no refusal, no timeout; and a third socket
// without SO_REUSEPORT is refused at every step. The predictions were written
// in the builder report before this file.

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

const holderEnv = "PROBE1654_HOLDER_SOCK"

// TestHolderChild1654 is the other user's holder in K3. It runs only when the
// parent starts it with holderEnv set: it receives h's descriptor over the unix
// socket, reports its uid, and holds the descriptor, never accepting, until its
// stdin closes or 60 s pass.
func TestHolderChild1654(t *testing.T) {
	path := os.Getenv(holderEnv)
	if path == "" {
		t.Skip("helper of TestKeepForm1654 (K3); runs only when started by it")
	}
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatalf("holder dial: %v", err)
	}
	uc := c.(*net.UnixConn)
	buf := make([]byte, 16)
	oob := make([]byte, syscall.CmsgSpace(4))
	_, oobn, _, _, err := uc.ReadMsgUnix(buf, oob)
	if err != nil {
		t.Fatalf("holder recvmsg: %v", err)
	}
	msgs, err := syscall.ParseSocketControlMessage(oob[:oobn])
	if err != nil || len(msgs) != 1 {
		t.Fatalf("holder control message: %v (%d)", err, len(msgs))
	}
	fds, err := syscall.ParseUnixRights(&msgs[0])
	if err != nil || len(fds) != 1 {
		t.Fatalf("holder rights: %v (%d)", err, len(fds))
	}
	held := fds[0] // held, never accepted on, until the parent is done
	_, _ = fmt.Fprintf(uc, "uid=%d fd=%d\n", os.Getuid(), held)
	done := make(chan struct{})
	go func() { _, _ = io.Copy(io.Discard, os.Stdin); close(done) }()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
	}
	_ = syscall.Close(held)
}

// otherUserHolder starts this test binary as user "nobody" through sudo -n and
// hands it a copy of h. It returns a stop func, or the reason it cannot.
func otherUserHolder(t *testing.T, h net.Listener) (stop func(), why string) {
	if err := exec.Command("sudo", "-n", "true").Run(); err != nil {
		return nil, "sudo -n is not allowed here: " + err.Error()
	}
	self, err := os.Executable()
	if err != nil {
		return nil, "os.Executable: " + err.Error()
	}
	// The go test binary sits in a 0700 build directory: copy it where
	// another user may run it.
	bin := filepath.Join(os.TempDir(), fmt.Sprintf("probe1654-holder-%d", os.Getpid()))
	src, err := os.ReadFile(self)
	if err != nil {
		return nil, "read test binary: " + err.Error()
	}
	if err := os.WriteFile(bin, src, 0o755); err != nil {
		return nil, "write holder binary: " + err.Error()
	}
	_ = os.Chmod(bin, 0o755)
	sock := filepath.Join(os.TempDir(), fmt.Sprintf("probe1654-holder-%d.sock", os.Getpid()))
	ul, err := net.Listen("unix", sock)
	if err != nil {
		_ = os.Remove(bin)
		return nil, "unix listen: " + err.Error()
	}
	_ = os.Chmod(sock, 0o777)
	cmd := exec.Command("sudo", "-n", "-u", "nobody", "/usr/bin/env", holderEnv+"="+sock,
		bin, "-test.run=^TestHolderChild1654$", "-test.count=1", "-test.v")
	stdin, _ := cmd.StdinPipe()
	cmd.Stdout, cmd.Stderr = os.Stderr, os.Stderr
	cleanup := func() {
		_ = stdin.Close()
		waited := make(chan struct{})
		go func() { _ = cmd.Wait(); close(waited) }()
		select {
		case <-waited:
		case <-time.After(10 * time.Second):
		}
		_ = ul.Close()
		_ = os.Remove(sock)
		_ = os.Remove(bin)
	}
	if err := cmd.Start(); err != nil {
		_ = ul.Close()
		_ = os.Remove(sock)
		_ = os.Remove(bin)
		return nil, "sudo -u nobody: " + err.Error()
	}
	_ = ul.(*net.UnixListener).SetDeadline(time.Now().Add(30 * time.Second))
	c, err := ul.Accept()
	if err != nil {
		cleanup()
		return nil, "the holder did not connect (can nobody run the binary?): " + err.Error()
	}
	defer c.Close()
	rc, _ := h.(*net.TCPListener).SyscallConn()
	var serr error
	_ = rc.Control(func(fd uintptr) {
		_, _, serr = c.(*net.UnixConn).WriteMsgUnix([]byte("h"), syscall.UnixRights(int(fd)), nil)
	})
	if serr != nil {
		cleanup()
		return nil, "send the descriptor: " + serr.Error()
	}
	_ = c.SetReadDeadline(time.Now().Add(20 * time.Second))
	ack, err := bufio.NewReader(c).ReadString('\n')
	if err != nil {
		cleanup()
		return nil, "holder ack: " + err.Error()
	}
	ack = strings.TrimSpace(ack)
	t.Logf("PROBE1654 K3 holder %s (test uid=%d, holder pid=%d)", ack, os.Getuid(), cmd.Process.Pid)
	if strings.HasPrefix(ack, "uid="+strconv.Itoa(os.Getuid())+" ") {
		cleanup()
		return nil, "the holder runs as the test's own uid, not another user"
	}
	return cleanup, ""
}

// sameUserHolder starts a child "sleep" that holds a copy of h.
func sameUserHolder(t *testing.T, h net.Listener) (stop func(), why string) {
	f, err := h.(*net.TCPListener).File()
	if err != nil {
		return nil, "File: " + err.Error()
	}
	cmd := exec.Command("sleep", "60")
	cmd.ExtraFiles = []*os.File{f}
	if err := cmd.Start(); err != nil {
		f.Close()
		return nil, "start sleep: " + err.Error()
	}
	f.Close()
	t.Logf("PROBE1654 K2 holder pid=%d (same uid=%d)", cmd.Process.Pid, os.Getuid())
	return func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }, ""
}

// keep makes the kept listener: SO_REUSEPORT on h, h's descriptor duplicated,
// accepting started on the duplicate (answers "1"), and the original closed.
func keep(h net.Listener) (net.Listener, error) {
	if err := setReusePort(h); err != nil {
		return nil, fmt.Errorf("SO_REUSEPORT on h: %w", err)
	}
	rc, err := h.(*net.TCPListener).SyscallConn()
	if err != nil {
		return nil, err
	}
	dup := -1
	var derr error
	_ = rc.Control(func(fd uintptr) {
		dup, derr = dupCloexec(int(fd))
	})
	if derr != nil {
		return nil, fmt.Errorf("dup: %w", derr)
	}
	f := os.NewFile(uintptr(dup), "kept")
	kept, err := net.FileListener(f) // its own descriptor; f's is closed next
	f.Close()
	if err != nil {
		return nil, fmt.Errorf("FileListener: %w", err)
	}
	if err := h.Close(); err != nil { // the original descriptor; the socket stays
		return nil, fmt.Errorf("close the original: %w", err)
	}
	go func() {
		for {
			c, err := kept.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("1"))
			_ = c.Close()
		}
	}()
	return kept, nil
}

func dupCloexec(fd int) (int, error) {
	r, _, e := syscall.Syscall(syscall.SYS_FCNTL, uintptr(fd), syscall.F_DUPFD_CLOEXEC, 0)
	if e != 0 {
		return -1, e
	}
	return int(r), nil
}

func keepCase(t *testing.T, v string, holder func(*testing.T, net.Listener) (func(), string)) {
	h, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := h.Addr().(*net.TCPAddr).Port
	inode := inodeOf(h)
	if holder != nil {
		stop, why := holder(t, h)
		if why != "" {
			t.Logf("PROBE1654 %s cannot: %s", v, why)
			_ = h.Close()
			t.Skipf("PROBE1654 %s cannot: %s", v, why)
		}
		defer stop()
	}
	c := &client{addr: h.Addr().String(), counts: map[int32]map[string]int{}}
	c.run()
	names := []string{"h-listening(nobody-accepting)", "kept(dup,original-closed)", "kept+loop-socket", "steady"}
	step := func(s string) {
		mustThird(t, v, s, port)
		t.Logf("PROBE1654 %s step=%s h-inode=%s listeners=%v", v, s, inode, listeners(port))
	}

	time.Sleep(phaseLen)
	step("0-h-listening")

	c.phase.Store(1)
	kept, err := keep(h)
	t.Logf("PROBE1654 %s keep=%s", v, errString(err))
	if err != nil {
		t.Errorf("PROBE1654 %s: keep: %v", v, err)
		show(t, v, names, c.finish())
		return
	}
	defer kept.Close()
	step("1-kept")
	time.Sleep(phaseLen)

	c.phase.Store(2)
	loop, err := loopListener(port)
	t.Logf("PROBE1654 %s loop-socket-bind+listen-beside-kept=%s", v, errString(err))
	if err != nil {
		t.Errorf("PROBE1654 %s: the loop socket could not bind beside the kept socket: %v", v, err)
		show(t, v, names, c.finish())
		return
	}
	defer loop.Close()
	step("2-kept+loop-socket")
	time.Sleep(phaseLen)

	c.phase.Store(3)
	time.Sleep(phaseLen)
	step("3-steady")
	counts := c.finish()
	show(t, v, names, counts)
	served, bad := 0, 0
	for p := range counts {
		for k, n := range counts[p] {
			if strings.HasPrefix(k, "served-by-") {
				served += n
			} else {
				bad += n
			}
		}
	}
	t.Logf("PROBE1654 %s total served=%d not-served=%d", v, served, bad)
	if bad > 0 {
		t.Errorf("PROBE1654 %s: %d connections were not answered by this process (reset, refused, timeout or closed)", v, bad)
	}
	if served == 0 {
		t.Errorf("PROBE1654 %s: no connection was served", v)
	}
}

func TestKeepForm1654(t *testing.T) {
	t.Logf("PROBE1654 kernel=%q tcp_migrate_req=%s uid=%d", uname(), sysctl("net.ipv4.tcp_migrate_req"), os.Getuid())
	t.Run("K1-no-copy", func(t *testing.T) { keepCase(t, "K1", nil) })
	t.Run("K2-idle-copy-same-user", func(t *testing.T) { keepCase(t, "K2", sameUserHolder) })
	t.Run("K3-idle-copy-other-user", func(t *testing.T) { keepCase(t, "K3", otherUserHolder) })
}
