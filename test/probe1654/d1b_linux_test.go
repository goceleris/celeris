//go:build linux

package probe1654

// TestD1b1654 is part A of celeris#1656 round 3 (bot msg_d4c278734794): after
// form C's sequence ends in a refusal (the handed socket's copy lives in
// another process, which never accepts), may a later SO_REUSEPORT listener of
// the same user, in a fresh process, bind and listen on the address, which
// main refuses? And which binds without SO_REUSEPORT restore main's refusal?
// The predictions were written in the builder report before this file.

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const laterEnv = "PROBE1654_LATER" // "4 0.0.0.0 port" or "6 :: port"

func sockaddrOf(family int, ip string, port int) unix.Sockaddr {
	if family == 4 {
		sa := &unix.SockaddrInet4{Port: port}
		copy(sa.Addr[:], net.ParseIP(ip).To4())
		return sa
	}
	sa := &unix.SockaddrInet6{Port: port}
	copy(sa.Addr[:], net.ParseIP(ip).To16())
	return sa
}

func afOf(family int) int {
	if family == 4 {
		return unix.AF_INET
	}
	return unix.AF_INET6
}

// TestD1bLaterChild1654 is the fresh process of TestD1b1654: it binds and
// listens with SO_REUSEADDR and SO_REUSEPORT on the address in laterEnv,
// prints the verdict, and when allowed answers "N" on every connection until
// its stdin closes.
func TestD1bLaterChild1654(t *testing.T) {
	spec := os.Getenv(laterEnv)
	if spec == "" {
		t.Skip("helper of TestD1b1654; runs only when started by it")
	}
	f := strings.Fields(spec)
	family, _ := strconv.Atoi(f[0])
	port, _ := strconv.Atoi(f[2])
	fd, err := unix.Socket(afOf(family), unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		fmt.Printf("LATER error socket: %v\n", err)
		return
	}
	_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
	_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
	if err := unix.Bind(fd, sockaddrOf(family, f[1], port)); err != nil {
		fmt.Printf("LATER refused bind: %v\n", err)
		return
	}
	if err := unix.Listen(fd, 4096); err != nil {
		fmt.Printf("LATER refused listen: %v\n", err)
		return
	}
	fmt.Printf("LATER allowed\n")
	file := os.NewFile(uintptr(fd), "later")
	ln, err := net.FileListener(file)
	_ = file.Close()
	if err != nil {
		fmt.Printf("LATER error FileListener: %v\n", err)
		return
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("N"))
			_ = c.Close()
		}
	}()
	_, _ = io.Copy(io.Discard, os.Stdin)
	_ = ln.Close()
}

type d1bShape struct {
	name   string
	listen func() (net.Listener, error)
	family int    // of the handed socket, and of the later bind
	ip     string // the handed (and later) address
	dials  []string
}

var d1bShapes = []d1bShape{
	{"ipv4-wildcard", func() (net.Listener, error) { return net.Listen("tcp4", "0.0.0.0:0") }, 4, "0.0.0.0", []string{"127.0.0.1"}},
	{"dual-stack-wildcard", func() (net.Listener, error) { return net.Listen("tcp", ":0") }, 6, "::", []string{"127.0.0.1", "::1"}},
	{"specific-127.0.0.1", func() (net.Listener, error) { return net.Listen("tcp4", "127.0.0.1:0") }, 4, "127.0.0.1", []string{"127.0.0.1"}},
}

// inodeListens1654 reports whether /proc/net/tcp or tcp6 lists a LISTEN entry
// with this inode.
func inodeListens1654(inode string) bool {
	for _, file := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		f, err := os.Open(file)
		if err != nil {
			continue
		}
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fs := strings.Fields(sc.Text())
			if len(fs) > 9 && fs[3] == "0A" && fs[9] == inode {
				_ = f.Close()
				return true
			}
		}
		_ = f.Close()
	}
	return false
}

// cSequence runs form C's sequence on h up to the refusal and reports what it
// saw: the option set, our socket bound and listening beside h, the option
// cleared, h drained and closed, the copy found, our socket closed.
func cSequence(sh d1bShape, h net.Listener, port int) string {
	inode := inodeOf(h)
	rc, _ := h.(*net.TCPListener).SyscallConn()
	var steps []string
	_ = rc.Control(func(fd uintptr) {
		if err := syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, soReusePort, 1); err != nil {
			steps = append(steps, "set="+err.Error())
		}
	})
	own, err := unix.Socket(afOf(sh.family), unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		own = -1
	} else {
		_ = unix.SetsockoptInt(own, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
		_ = unix.SetsockoptInt(own, unix.SOL_SOCKET, unix.SO_REUSEPORT, 1)
		if err = unix.Bind(own, sockaddrOf(sh.family, sh.ip, port)); err == nil {
			err = unix.Listen(own, 4096)
		}
	}
	steps = append(steps, "own="+errString(err))
	drained := 0
	_ = rc.Control(func(fd uintptr) {
		_ = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, soReusePort, 0)
		// The holder's copy was passed through os/exec, whose Fd() put the
		// shared file description into blocking mode: without this the
		// drain's accept4 blocks on an empty queue (run 48169013783).
		_ = unix.SetNonblock(int(fd), true)
		for {
			nfd, _, err := unix.Accept4(int(fd), unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
			if err != nil {
				break
			}
			drained++
			_ = unix.Close(nfd)
		}
	})
	_ = h.Close()
	steps = append(steps, fmt.Sprintf("drained=%d", drained), fmt.Sprintf("copy-found=%v", inodeListens1654(inode)))
	if own >= 0 {
		_ = unix.Close(own)
	}
	return strings.Join(steps, " ")
}

// tryReset binds, without SO_REUSEPORT, a socket of the given kind on port and
// closes it, and reports the bind's result.
func tryReset(kind string, sh d1bShape, port int) string {
	var fam int
	var sa unix.Sockaddr
	v6only, reuseAddr := false, false
	switch kind {
	case "other-loopback":
		fam, sa = unix.AF_INET, sockaddrOf(4, "127.0.0.2", port)
	case "ipv6-only":
		fam, sa, v6only = unix.AF_INET6, sockaddrOf(6, "::", port), true
	case "same-address":
		fam, sa, reuseAddr = afOf(sh.family), sockaddrOf(sh.family, sh.ip, port), true
	}
	fd, err := unix.Socket(fam, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return "socket:" + err.Error()
	}
	defer func() { _ = unix.Close(fd) }()
	if v6only {
		_ = unix.SetsockoptInt(fd, unix.IPPROTO_IPV6, unix.IPV6_V6ONLY, 1)
	}
	if reuseAddr {
		_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_REUSEADDR, 1)
	}
	if err := unix.Bind(fd, sa); err != nil {
		if errors.Is(err, unix.EADDRINUSE) {
			return "conflicts(EADDRINUSE)"
		}
		return "error(" + err.Error() + ")"
	}
	return "BOUND"
}

// laterBind runs the fresh process's bind, and when it is allowed, counts 200
// new connections per dial address by where they end.
func laterBind(sh d1bShape, port int) string {
	cmd := exec.Command(os.Args[0], "-test.run=^TestD1bLaterChild1654$", "-test.count=1")
	cmd.Env = append(os.Environ(), fmt.Sprintf("%s=%d %s %d", laterEnv, sh.family, sh.ip, port))
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		return "child:" + err.Error()
	}
	defer func() {
		_ = stdin.Close()
		waited := make(chan struct{})
		go func() { _ = cmd.Wait(); close(waited) }()
		select {
		case <-waited:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-waited
		}
	}()
	verdict := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			if strings.HasPrefix(sc.Text(), "LATER ") {
				verdict <- strings.TrimPrefix(sc.Text(), "LATER ")
				break
			}
		}
		_, _ = io.Copy(io.Discard, stdout)
	}()
	var v string
	select {
	case v = <-verdict:
	case <-time.After(30 * time.Second):
		return "no-verdict"
	}
	if v != "allowed" {
		return "later=" + strings.ReplaceAll(v, " ", "_")
	}
	parts := []string{"later=ALLOWED"}
	for _, ip := range sh.dials {
		var newN, hang, reset, refused, other atomic.Int64
		var wg sync.WaitGroup
		addr := net.JoinHostPort(ip, strconv.Itoa(port))
		for range 200 {
			wg.Go(func() {
				c, err := net.DialTimeout("tcp", addr, time.Second)
				if err != nil {
					if errors.Is(err, syscall.ECONNREFUSED) {
						refused.Add(1)
					} else {
						other.Add(1)
					}
					return
				}
				defer func() { _ = c.Close() }()
				_ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
				b := make([]byte, 1)
				_, err = io.ReadFull(c, b)
				var ne net.Error
				switch {
				case err == nil && b[0] == 'N':
					newN.Add(1)
				case errors.As(err, &ne) && ne.Timeout():
					hang.Add(1)
				case err != nil:
					reset.Add(1)
				default:
					other.Add(1)
				}
			})
		}
		wg.Wait()
		parts = append(parts, fmt.Sprintf("via=%s new=%d hang=%d reset=%d refused=%d other=%d",
			ip, newN.Load(), hang.Load(), reset.Load(), refused.Load(), other.Load()))
	}
	return strings.Join(parts, " ")
}

// holdCopyD1b starts the holder: a process with a copy of h that never
// accepts. It returns the func that ends it.
func holdCopyD1b(h net.Listener) (func(), error) {
	f, err := h.(*net.TCPListener).File()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command("sleep", "120")
	cmd.ExtraFiles = []*os.File{f}
	if err := cmd.Start(); err != nil {
		_ = f.Close()
		return nil, err
	}
	_ = f.Close()
	return func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }, nil
}

// d1bCaseCap bounds one (shape, case) row; a row past it prints TIMEOUT and
// the test goes on.
const d1bCaseCap = 45 * time.Second

func runD1bCase(sh d1bShape, cs string, stops chan<- func()) string {
	h, err := sh.listen()
	if err != nil {
		return "cannot-listen:" + err.Error()
	}
	port := h.Addr().(*net.TCPAddr).Port
	v6only := ""
	if sh.family == 6 {
		rc, _ := h.(*net.TCPListener).SyscallConn()
		_ = rc.Control(func(fd uintptr) {
			v, _ := unix.GetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_V6ONLY)
			v6only = fmt.Sprintf(" handed=%v IPV6_V6ONLY=%d", h.Addr(), v)
		})
	}
	stop, err := holdCopyD1b(h)
	if err != nil {
		_ = h.Close()
		return "holder:" + err.Error()
	}
	stops <- stop
	var seq, reset string
	if cs == "control" {
		_ = h.Close() // main: the handed listener closed, nothing bound beside it
		seq = "main-close-only"
	} else {
		seq = cSequence(sh, h, port)
	}
	if r, ok := strings.CutPrefix(cs, "after-C+reset:"); ok {
		reset = "reset=" + tryReset(r, sh, port)
	}
	res := laterBind(sh, port)
	return fmt.Sprintf("port=%d%s seq=[%s] %s %s", port, v6only, seq, reset, res)
}

func TestD1b1654(t *testing.T) {
	t.Logf("PROBE1654 kernel=%q bindv6only=%s", uname(), sysctl("net.ipv6.bindv6only"))
	cases := []string{"control", "after-C", "after-C+reset:other-loopback", "after-C+reset:ipv6-only", "after-C+reset:same-address"}
	for _, sh := range d1bShapes {
		for _, cs := range cases {
			stops := make(chan func(), 1)
			row := make(chan string, 1)
			go func() { row <- runD1bCase(sh, cs, stops) }()
			var line string
			select {
			case line = <-row:
			case <-time.After(d1bCaseCap):
				line = "TIMEOUT after " + d1bCaseCap.String()
			}
			select {
			case stop := <-stops:
				stop() // the holder goes, whatever the row
			default:
			}
			t.Logf("PROBE1654 D1B shape=%s case=%s %s", sh.name, cs, line)
		}
	}
}
