package limit

import (
	"bytes"
	"io"
	"net"
	"os"
	"runtime"
	"syscall"
	"testing"
	"time"
)

// The wrapper keeps what a *net.TCPConn offers: every optional interface the
// type has is forwarded, and NetConn returns the real connection.

var (
	_ io.ReaderFrom = (*Conn)(nil)
	_ io.WriterTo   = (*Conn)(nil)
	_ syscall.Conn  = (*Conn)(nil)
)

// tcpPair returns the two ends of a loopback connection.
func tcpPair(t *testing.T) (client, server *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	type res struct {
		c   net.Conn
		err error
	}
	ch := make(chan res, 1)
	go func() { c, err := ln.Accept(); ch <- res{c, err} }()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	r := <-ch
	if r.err != nil {
		t.Fatal(r.err)
	}
	t.Cleanup(func() { _ = c.Close(); _ = r.c.Close() })
	return c.(*net.TCPConn), r.c.(*net.TCPConn)
}

func TestNetConnReturnsTheRealConnection(t *testing.T) {
	_, srv := tcpPair(t)
	l := New(1)
	l.TryAcquire()
	w := WrapConn(srv, l)
	nc, ok := w.(interface{ NetConn() net.Conn })
	if !ok {
		t.Fatal("the wrapper has no NetConn")
	}
	if got := nc.NetConn(); got != net.Conn(srv) {
		t.Fatalf("NetConn() = %T %p, want the wrapped *net.TCPConn", got, got)
	}
	if _, ok := w.(*net.TCPConn); ok {
		t.Fatal("a type assertion to *net.TCPConn passed on the wrapper; it is documented to fail")
	}
	// Closing the real connection gives no slot back; closing the wrapper does.
	_ = nc.NetConn().Close()
	if n := l.Count(); n != 1 {
		t.Fatalf("count %d after closing the real conn, want 1", n)
	}
	_ = w.Close()
	if n := l.Count(); n != 0 {
		t.Fatalf("count %d after closing the wrapper, want 0", n)
	}
}

// With no limit the connection is handed out as it is: the same value, the same
// type, no NetConn.
func TestNoLimitHandsOutTheRealConnection(t *testing.T) {
	_, srv := tcpPair(t)
	got := WrapConn(srv, nil)
	if got != net.Conn(srv) {
		t.Fatal("WrapConn with a nil limiter returned another value")
	}
	if _, ok := got.(*net.TCPConn); !ok {
		t.Fatalf("type %T, want *net.TCPConn", got)
	}
	if _, ok := got.(interface{ NetConn() net.Conn }); ok {
		t.Fatal("an unwrapped *net.TCPConn has a NetConn")
	}
}

// rec records which optional method reached the wrapped connection.
type rec struct {
	net.Conn
	calls []string
}

func (r *rec) note(s string) { r.calls = append(r.calls, s) }

func (r *rec) CloseRead() error  { r.note("CloseRead"); return nil }
func (r *rec) CloseWrite() error { r.note("CloseWrite"); return nil }
func (r *rec) SetKeepAlive(bool) error {
	r.note("SetKeepAlive")
	return nil
}
func (r *rec) SetKeepAlivePeriod(time.Duration) error { r.note("SetKeepAlivePeriod"); return nil }
func (r *rec) SetKeepAliveConfig(net.KeepAliveConfig) error {
	r.note("SetKeepAliveConfig")
	return nil
}
func (r *rec) SetLinger(int) error      { r.note("SetLinger"); return nil }
func (r *rec) SetNoDelay(bool) error    { r.note("SetNoDelay"); return nil }
func (r *rec) SetReadBuffer(int) error  { r.note("SetReadBuffer"); return nil }
func (r *rec) SetWriteBuffer(int) error { r.note("SetWriteBuffer"); return nil }
func (r *rec) MultipathTCP() (bool, error) {
	r.note("MultipathTCP")
	return true, nil
}
func (r *rec) File() (*os.File, error) { r.note("File"); return nil, nil }
func (r *rec) SyscallConn() (syscall.RawConn, error) {
	r.note("SyscallConn")
	return nil, nil
}
func (r *rec) ReadFrom(io.Reader) (int64, error) { r.note("ReadFrom"); return 7, nil }
func (r *rec) WriteTo(io.Writer) (int64, error)  { r.note("WriteTo"); return 9, nil }

func TestEveryOptionalMethodIsForwarded(t *testing.T) {
	r := &rec{}
	l := New(1)
	c := WrapConn(r, l).(*Conn)
	_ = c.CloseRead()
	_ = c.CloseWrite()
	_ = c.SetKeepAlive(true)
	_ = c.SetKeepAlivePeriod(time.Second)
	_ = c.SetKeepAliveConfig(net.KeepAliveConfig{})
	_ = c.SetLinger(0)
	_ = c.SetNoDelay(true)
	_ = c.SetReadBuffer(1)
	_ = c.SetWriteBuffer(1)
	if ok, err := c.MultipathTCP(); !ok || err != nil {
		t.Fatalf("MultipathTCP = %v, %v", ok, err)
	}
	if _, err := c.File(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.SyscallConn(); err != nil {
		t.Fatal(err)
	}
	if n, _ := c.ReadFrom(bytes.NewReader(nil)); n != 7 {
		t.Fatalf("ReadFrom returned %d, want the wrapped one's 7", n)
	}
	if n, _ := c.WriteTo(io.Discard); n != 9 {
		t.Fatalf("WriteTo returned %d, want the wrapped one's 9", n)
	}
	want := []string{"CloseRead", "CloseWrite", "SetKeepAlive", "SetKeepAlivePeriod", "SetKeepAliveConfig",
		"SetLinger", "SetNoDelay", "SetReadBuffer", "SetWriteBuffer", "MultipathTCP", "File", "SyscallConn", "ReadFrom", "WriteTo"}
	if len(r.calls) != len(want) {
		t.Fatalf("forwarded %v, want %v", r.calls, want)
	}
	for i := range want {
		if r.calls[i] != want[i] {
			t.Fatalf("forwarded %v, want %v", r.calls, want)
		}
	}
}

// On a real *net.TCPConn the forwarded methods do what the connection's own do.
func TestForwardedMethodsOnARealTCPConn(t *testing.T) {
	cli, srv := tcpPair(t)
	l := New(1)
	l.TryAcquire()
	w := WrapConn(srv, l).(*Conn)

	for name, err := range map[string]error{
		"SetKeepAlive":       w.SetKeepAlive(true),
		"SetKeepAlivePeriod": w.SetKeepAlivePeriod(30 * time.Second),
		"SetKeepAliveConfig": w.SetKeepAliveConfig(net.KeepAliveConfig{Enable: true}),
		"SetNoDelay":         w.SetNoDelay(true),
		"SetLinger":          w.SetLinger(-1),
		"SetReadBuffer":      w.SetReadBuffer(64 << 10),
		"SetWriteBuffer":     w.SetWriteBuffer(64 << 10),
	} {
		if err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := w.MultipathTCP(); err != nil {
		t.Errorf("MultipathTCP: %v", err)
	}
	rc, err := w.SyscallConn()
	if err != nil || rc == nil {
		t.Fatalf("SyscallConn = %v, %v", rc, err)
	}
	if err := rc.Control(func(fd uintptr) {
		if fd == 0 {
			t.Error("descriptor 0")
		}
	}); err != nil {
		t.Fatal(err)
	}
	f, err := w.File()
	if err != nil || f == nil {
		t.Fatalf("File = %v, %v", f, err)
	}
	_ = f.Close()
	if n := l.Count(); n != 1 {
		t.Fatalf("closing the File gave a slot back: count %d", n)
	}

	// CloseWrite: the peer reads EOF; the wrapper still reads.
	if err := w.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = cli.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := cli.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("peer read after CloseWrite: %v, want EOF", err)
	}
	if _, err := cli.Write([]byte("x")); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 1)
	_ = w.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.ReadFull(w, b); err != nil || b[0] != 'x' {
		t.Fatalf("wrapper read after CloseWrite: %q, %v", b, err)
	}
	// CloseRead returns what the real connection returns.
	if err := w.CloseRead(); err != nil {
		t.Fatal(err)
	}
}

// ReadFrom and WriteTo move bytes through the wrapped connection (the splice
// and sendfile path of a *net.TCPConn, which net/http uses for a file).
func TestReadFromAndWriteToMoveBytes(t *testing.T) {
	cli, srv := tcpPair(t)
	l := New(1)
	l.TryAcquire()
	w := WrapConn(srv, l).(*Conn)

	payload := bytes.Repeat([]byte("celeris"), 40000)
	f, err := os.CreateTemp(t.TempDir(), "p")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	_, _ = f.Write(payload)
	_, _ = f.Seek(0, io.SeekStart)

	done := make(chan []byte, 1)
	go func() {
		got, _ := io.ReadAll(cli)
		done <- got
	}()
	n, err := io.Copy(w, f) // io.Copy takes ReaderFrom: the wrapper's, which forwards
	if err != nil || n != int64(len(payload)) {
		t.Fatalf("ReadFrom: %d, %v", n, err)
	}
	_ = w.CloseWrite()
	if got := <-done; !bytes.Equal(got, payload) {
		t.Fatalf("peer got %d bytes, want %d", len(got), len(payload))
	}

	// WriteTo: the other direction.
	cli2, srv2 := tcpPair(t)
	w2 := WrapConn(srv2, New(1)).(*Conn)
	go func() { _, _ = cli2.Write(payload); _ = cli2.Close() }()
	var out bytes.Buffer
	if n, err := w2.WriteTo(&out); err != nil || n != int64(len(payload)) || !bytes.Equal(out.Bytes(), payload) {
		t.Fatalf("WriteTo: %d, %v, %d bytes", n, err, out.Len())
	}
}

// A wrapped connection that has none of the optional methods (net.Pipe) gets
// the fallbacks: the copies work, the setters report that they are unsupported.
func TestFallbacksWithoutOptionalMethods(t *testing.T) {
	a, b := net.Pipe()
	defer func() { _ = a.Close(); _ = b.Close() }()
	w := WrapConn(a, New(1)).(*Conn)
	if err := w.SetNoDelay(true); err == nil {
		t.Error("SetNoDelay on a pipe reported success")
	}
	if _, err := w.File(); err == nil {
		t.Error("File on a pipe reported success")
	}
	if _, err := w.SyscallConn(); err == nil {
		t.Error("SyscallConn on a pipe reported success")
	}
	go func() { _, _ = b.Write([]byte("hello")); _ = b.Close() }()
	var out bytes.Buffer
	if n, err := w.WriteTo(&out); err != nil || n != 5 || out.String() != "hello" {
		t.Fatalf("WriteTo fallback: %d, %v, %q", n, err, out.String())
	}
	a2, b2 := net.Pipe()
	defer func() { _ = a2.Close(); _ = b2.Close() }()
	w2 := WrapConn(a2, New(1)).(*Conn)
	got := make(chan string, 1)
	go func() { x, _ := io.ReadAll(b2); got <- string(x) }()
	if n, err := w2.ReadFrom(bytes.NewReader([]byte("world"))); err != nil || n != 5 {
		t.Fatalf("ReadFrom fallback: %d, %v", n, err)
	}
	_ = w2.Close()
	if s := <-got; s != "world" {
		t.Fatalf("peer got %q", s)
	}
}

// serverEnd returns the accepted end of a loopback connection and keeps no
// reference to it (the client end is closed at the end of the test), so that
// dropping it makes it unreachable.
func serverEnd(t *testing.T) *net.TCPConn {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	ch := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); ch <- c }()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return (<-ch).(*net.TCPConn)
}

// gcUntil runs the collector until f reports true, or fails after a while.
func gcUntil(t *testing.T, what string, f func() bool) {
	t.Helper()
	for dl := time.Now().Add(10 * time.Second); time.Now().Before(dl); time.Sleep(10 * time.Millisecond) {
		runtime.GC()
		if f() {
			return
		}
	}
	t.Fatalf("%s: not true after 10 s of collections", what)
}

// A wrapper dropped without Close gives its slot back when the connection is
// collected, once; a Close first and the collection later give it back once in
// all; and the slot stays held while anything keeps the connection (NetConn).
func TestDroppedConnGivesItsSlotBack(t *testing.T) {
	l := New(4)

	// Dropped, never closed: released by the cleanup.
	func() {
		srv := serverEnd(t)
		l.TryAcquire()
		w := WrapConn(srv, l)
		_ = w
	}()
	gcUntil(t, "the dropped wrapper's slot", func() bool { return l.Count() == 0 })

	// Closed, then dropped: released once (the cleanup is stopped; a second
	// release would take the count under zero).
	func() {
		srv := serverEnd(t)
		l.TryAcquire()
		w := WrapConn(srv, l)
		_ = w.Close()
	}()
	for range 5 {
		runtime.GC()
		time.Sleep(10 * time.Millisecond)
	}
	if n := l.Count(); n != 0 {
		t.Fatalf("count %d after Close and a collection, want 0 (released once)", n)
	}

	// The wrapper is dropped but the real connection is kept: the slot stays
	// held, and goes with the connection.
	func() {
		srv := serverEnd(t)
		l.TryAcquire()
		inner := WrapConn(srv, l).(interface{ NetConn() net.Conn }).NetConn()
		for range 5 {
			runtime.GC()
			time.Sleep(10 * time.Millisecond)
		}
		if n := l.Count(); n != 1 {
			t.Fatalf("count %d while the real connection is kept, want 1", n)
		}
		runtime.KeepAlive(inner)
	}()
	gcUntil(t, "the slot of a dropped real connection", func() bool { return l.Count() == 0 })
}

// A connection of a type without a known pointer (the cleanup hangs on the
// wrapper) is released too, and a double release stays impossible.
func TestDroppedOtherConnTypeAndSlotOnce(t *testing.T) {
	l := New(2)
	func() {
		a, b := net.Pipe()
		defer func() { _ = b.Close() }()
		l.TryAcquire()
		w := WrapConn(a, l)
		_ = w
	}()
	gcUntil(t, "the slot of a dropped pipe conn", func() bool { return l.Count() == 0 })

	s := &slot{l: l}
	l.TryAcquire()
	s.release()
	s.release()
	if n := l.Count(); n != 0 {
		t.Fatalf("two releases of one slot left the count at %d, want 0", n)
	}
}
