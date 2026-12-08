//go:build linux

// Package probe1654 is the kernel probe of celeris#1654: can a listening TCP
// socket that was bound WITHOUT SO_REUSEPORT (what net.Listen makes, and what
// StartWithListener is handed) be given SO_REUSEPORT afterwards, so that the
// engine's own sockets bind beside it and the port is never free during the
// hand-over? It touches no celeris code. Every line it prints that matters
// starts with "PROBE1654 ".
//
// Variant A (the shape #1654 asks about): the handed socket h listens; set
// SO_REUSEPORT on h; a second socket (SO_REUSEADDR+SO_REUSEPORT, as the
// engines' loops) binds and listens beside it; h is closed. Variant C is A with
// h's queue accepted (drained) just before h is closed.
//
// Variants B1 and B2 (the port-hold form): as A, but beside h binds a
// NON-listening hold, SO_REUSEPORT only (B1, as portcheck.startHold and
// bindiag.ResolvePort0) or SO_REUSEADDR+SO_REUSEPORT (B2); h is closed; then the
// loop socket binds and listens beside the hold; then the hold is closed.
//
// At every step a "third" socket that sets no SO_REUSEPORT tries the port
// three ways: bind with SO_REUSEADDR (what net.Listen and #1606's probe set),
// bind with nothing, and bind+listen with SO_REUSEADDR (another Go server on
// that port). In A and C all three must be refused at every step. A "joiner"
// (SO_REUSEADDR+SO_REUSEPORT, not listening: another engine of the same user)
// is recorded, not judged.
//
// Throughout, a client opens a connection every 2 ms and reads one byte with
// a 3 s deadline. Nobody ever accepts on h (StartWithListener's caller must
// not); the loop socket's accept answers "2". Each connection is counted under
// the phase it was dialled in, by what became of it.
package probe1654

import (
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// soReusePort is SO_REUSEPORT on every Linux architecture Go supports
// (syscall.SO_REUSEPORT is not defined on all of them).
const soReusePort = 0xf

const phaseLen = 250 * time.Millisecond

func uname() string {
	return sysctl("kernel.osrelease") + " " + runtime.GOARCH
}

func sysctl(name string) string {
	b, err := os.ReadFile("/proc/sys/" + strings.ReplaceAll(name, ".", "/"))
	if err != nil {
		return "unreadable"
	}
	return strings.TrimSpace(string(b))
}

func sa(port int) *syscall.SockaddrInet4 {
	return &syscall.SockaddrInet4{Port: port, Addr: [4]byte{127, 0, 0, 1}}
}

// rawSocket makes a TCP socket with the options asked, bound to 127.0.0.1:port.
func rawSocket(port int, reuseAddr, reusePort bool) (int, error) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("socket: %w", err)
	}
	if reuseAddr {
		if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
			syscall.Close(fd)
			return -1, fmt.Errorf("SO_REUSEADDR: %w", err)
		}
	}
	if reusePort {
		if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, soReusePort, 1); err != nil {
			syscall.Close(fd)
			return -1, fmt.Errorf("SO_REUSEPORT: %w", err)
		}
	}
	if err := syscall.Bind(fd, sa(port)); err != nil {
		syscall.Close(fd)
		return -1, fmt.Errorf("bind: %w", err)
	}
	return fd, nil
}

// bindVerdict tries one bind and closes the socket at once.
func bindVerdict(port int, reuseAddr, reusePort bool) string {
	fd, err := rawSocket(port, reuseAddr, reusePort)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return "refused"
		}
		return "error(" + err.Error() + ")"
	}
	syscall.Close(fd)
	return "ALLOWED"
}

// loopListener is a socket as an engine loop makes it, listening, wrapped so
// that Go accepts on it; it answers every connection with "2".
func loopListener(port int) (net.Listener, error) {
	fd, err := rawSocket(port, true, true)
	if err != nil {
		return nil, err
	}
	if err := syscall.Listen(fd, 4096); err != nil {
		syscall.Close(fd)
		return nil, fmt.Errorf("listen: %w", err)
	}
	f := os.NewFile(uintptr(fd), "loop")
	ln, err := net.FileListener(f) // dups fd
	f.Close()
	if err != nil {
		return nil, fmt.Errorf("FileListener: %w", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			_, _ = c.Write([]byte("2"))
			_ = c.Close()
		}
	}()
	return ln, nil
}

func setReusePort(ln net.Listener) error {
	rc, err := ln.(*net.TCPListener).SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := rc.Control(func(fd uintptr) {
		serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, soReusePort, 1)
	}); err != nil {
		return err
	}
	return serr
}

// client dials addr every 2 ms until stop, counting outcomes per phase.
type client struct {
	addr   string
	phase  atomic.Int32
	stop   atomic.Bool
	mu     sync.Mutex
	counts map[int32]map[string]int
	wg     sync.WaitGroup
}

func (c *client) record(p int32, what string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.counts[p] == nil {
		c.counts[p] = map[string]int{}
	}
	c.counts[p][what]++
}

func classify(err error) string {
	var ne net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return "refused"
	case errors.Is(err, syscall.ECONNRESET):
		return "reset"
	case errors.Is(err, io.EOF):
		return "closed-unanswered"
	case errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	}
	return "other(" + err.Error() + ")"
}

func (c *client) one(p int32) {
	defer c.wg.Done()
	conn, err := net.DialTimeout("tcp4", c.addr, 500*time.Millisecond)
	if err != nil {
		c.record(p, "dial-"+classify(err))
		return
	}
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	b := make([]byte, 1)
	if _, err := io.ReadFull(conn, b); err != nil {
		c.record(p, "read-"+classify(err))
		return
	}
	c.record(p, "served-by-"+string(b))
}

func (c *client) run() {
	go func() {
		for !c.stop.Load() {
			c.wg.Add(1)
			go c.one(c.phase.Load())
			time.Sleep(2 * time.Millisecond)
		}
	}()
}

func (c *client) finish() map[int32]map[string]int {
	c.stop.Store(true)
	time.Sleep(10 * time.Millisecond)
	c.wg.Wait()
	return c.counts
}

func show(t *testing.T, variant string, names []string, counts map[int32]map[string]int) {
	for p, name := range names {
		m := counts[int32(p)]
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%d", k, m[k]))
		}
		t.Logf("PROBE1654 %s conns phase=%d(%s) %s", variant, p, name, strings.Join(parts, " "))
	}
}

// bindListenVerdict binds and listens one socket (what a Go server on that
// exact port does) and closes it at once.
func bindListenVerdict(port int, reuseAddr, reusePort bool) string {
	fd, err := rawSocket(port, reuseAddr, reusePort)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return "refused"
		}
		return "error(" + err.Error() + ")"
	}
	defer syscall.Close(fd)
	if err := syscall.Listen(fd, 16); err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			return "refused-at-listen"
		}
		return "error(listen: " + err.Error() + ")"
	}
	return "ALLOWED"
}

// third tries, without SO_REUSEPORT, a bind with SO_REUSEADDR (net.Listen's
// and #1606's probe's options), a bind with nothing, and a bind+listen with
// SO_REUSEADDR (another Go server on that port); it records the joiner. It
// reports whether all three were refused.
func third(t *testing.T, variant, step string, port int) bool {
	goLike := bindVerdict(port, true, false)
	plain := bindVerdict(port, false, false)
	server := bindListenVerdict(port, true, false)
	joiner := bindVerdict(port, true, true)
	t.Logf("PROBE1654 %s step=%s third-bind(SO_REUSEADDR)=%s third-bind(none)=%s third-bind+listen(SO_REUSEADDR)=%s joiner(SO_REUSEADDR+SO_REUSEPORT,same uid)=%s",
		variant, step, goLike, plain, server, joiner)
	return strings.HasPrefix(goLike, "refused") && strings.HasPrefix(plain, "refused") && strings.HasPrefix(server, "refused")
}

func mustThird(t *testing.T, variant, step string, port int) {
	if !third(t, variant, step, port) {
		t.Errorf("PROBE1654 %s step=%s: a socket without SO_REUSEPORT was not refused", variant, step)
	}
}

func TestKernelHandover1654(t *testing.T) {
	t.Logf("PROBE1654 kernel=%q tcp_migrate_req=%s somaxconn=%s ip_local_port_range=%q",
		uname(), sysctl("net.ipv4.tcp_migrate_req"), sysctl("net.core.somaxconn"), sysctl("net.ipv4.ip_local_port_range"))
	t.Run("A-loop-socket-beside-the-handed-socket", func(t *testing.T) { variantA(t, false) })
	t.Run("C-as-A-and-drain-the-handed-socket-before-its-close", func(t *testing.T) { variantA(t, true) })
	t.Run("B1-hold-SO_REUSEPORT-only", func(t *testing.T) { variantB(t, false) })
	t.Run("B2-hold-SO_REUSEADDR+SO_REUSEPORT", func(t *testing.T) { variantB(t, true) })
}

// drain accepts, for a short while, whatever is queued on h and answers "1".
func drain(h net.Listener) int {
	n := 0
	tl := h.(*net.TCPListener)
	for {
		_ = tl.SetDeadline(time.Now().Add(5 * time.Millisecond))
		c, err := tl.Accept()
		if err != nil {
			return n
		}
		n++
		_, _ = c.Write([]byte("1"))
		_ = c.Close()
	}
}

// variantA is the shape #1654 asks about; with drainFirst it is variant C.
// Judged: SO_REUSEPORT can be set on the listening h, the loop socket binds and
// listens beside it, no socket without SO_REUSEPORT binds at any step, and no
// connection is refused once the loop socket listens.
func variantA(t *testing.T, drainFirst bool) {
	v := "A"
	if drainFirst {
		v = "C"
	}
	h, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := h.Addr().(*net.TCPAddr).Port
	c := &client{addr: h.Addr().String(), counts: map[int32]map[string]int{}}
	c.run()
	names := []string{"h-listening", "h+SO_REUSEPORT", "h+loop-socket", "loop-socket-alone(h-closed)", "steady"}

	time.Sleep(phaseLen)
	mustThird(t, v, "0-h-listening", port)

	c.phase.Store(1)
	err = setReusePort(h)
	t.Logf("PROBE1654 %s setsockopt(SO_REUSEPORT)-on-listening-h=%v", v, errString(err))
	if err != nil {
		t.Errorf("PROBE1654 %s: setsockopt SO_REUSEPORT on the listening socket: %v", v, err)
	}
	mustThird(t, v, "1-h+SO_REUSEPORT", port)
	time.Sleep(phaseLen)

	c.phase.Store(2)
	loop, err := loopListener(port)
	t.Logf("PROBE1654 %s loop-socket-bind+listen-beside-h=%v", v, errString(err))
	if err != nil {
		t.Errorf("PROBE1654 %s: the loop socket could not bind and listen beside h: %v", v, err)
		_ = h.Close()
		show(t, v, names, c.finish())
		return
	}
	defer loop.Close()
	mustThird(t, v, "2-h+loop-socket", port)
	time.Sleep(phaseLen)

	c.phase.Store(3)
	if drainFirst {
		t.Logf("PROBE1654 %s drained-from-h-before-close=%d", v, drain(h))
	}
	_ = h.Close()
	mustThird(t, v, "3-h-closed", port)
	time.Sleep(phaseLen)

	c.phase.Store(4)
	time.Sleep(phaseLen)
	counts := c.finish()
	show(t, v, names, counts)
	for p := int32(2); p <= 4; p++ {
		if n := counts[p]["dial-refused"]; n > 0 {
			t.Errorf("PROBE1654 %s: %d connections refused in phase %d (%s): the port had no listener", v, n, p, names[p])
		}
	}
}

// variantB is the port-hold form. Reported, not judged: it is the form the
// first reading proposed, and the probe is what decides it.
func variantB(t *testing.T, holdReuseAddr bool) {
	v := "B1"
	if holdReuseAddr {
		v = "B2"
	}
	h, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := h.Addr().(*net.TCPAddr).Port
	c := &client{addr: h.Addr().String(), counts: map[int32]map[string]int{}}
	c.run()
	names := []string{"h-listening", "h+SO_REUSEPORT+hold", "hold-alone(h-closed)", "hold+loop-socket", "loop-socket-alone(hold-closed)"}
	defer func() { show(t, v, names, c.finish()) }()

	time.Sleep(phaseLen)
	third(t, v, "0-h-listening", port)

	c.phase.Store(1)
	err = setReusePort(h)
	hold, herr := rawSocket(port, holdReuseAddr, true)
	t.Logf("PROBE1654 %s setsockopt(SO_REUSEPORT)-on-listening-h=%v hold(not-listening)-bind-beside-h=%v", v, errString(err), errString(herr))
	if err != nil || herr != nil {
		_ = h.Close()
		return
	}
	third(t, v, "1-h+hold", port)
	time.Sleep(phaseLen)

	c.phase.Store(2)
	_ = h.Close()
	third(t, v, "2-hold-alone", port)
	time.Sleep(phaseLen)

	c.phase.Store(3)
	loop, err := loopListener(port)
	t.Logf("PROBE1654 %s loop-socket-bind+listen-beside-hold=%v", v, errString(err))
	if err != nil {
		syscall.Close(hold)
		return
	}
	defer loop.Close()
	third(t, v, "3-hold+loop-socket", port)
	time.Sleep(phaseLen)

	c.phase.Store(4)
	syscall.Close(hold)
	third(t, v, "4-loop-socket-alone", port)
	time.Sleep(phaseLen)
}

func errString(err error) string {
	if err == nil {
		return "ok"
	}
	return err.Error()
}
