package websocket

import (
	"bufio"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// Concurrent writers on one Conn. The package documents that any number of
// goroutines may call the write methods at the same time because each
// message or control frame is written whole under a per-connection lock.
// These tests drive two writer goroutines (data and data, data and control,
// data and close, the Hub next to a direct writer) plus the read goroutine's
// automatic pong, check every frame on the wire for interleaving and
// per-writer order, and run them on every engine. The pool variants set
// Config.WriteBufferPool (std only): WritePing, the automatic pong and the
// close frame once returned the pooled bufio.Writer after releasing the
// write lock, a data race that without -race ended in a nil dereference in
// bufio.Writer.Flush.

type cwPool struct{ p sync.Pool }

func (w *cwPool) Get(dst io.Writer) *bufio.Writer {
	if v := w.p.Get(); v != nil {
		bw := v.(*bufio.Writer)
		bw.Reset(dst)
		return bw
	}
	return bufio.NewWriterSize(dst, 4096)
}
func (w *cwPool) Put(bw *bufio.Writer) { w.p.Put(bw) }

var cwSizes = []int{12, 100, 125, 126, 4095, 4096, 4097, 20000, 70000}

func cwPayload(tag byte, seq int) []byte {
	n := cwSizes[(seq*7+int(tag))%len(cwSizes)]
	head := fmt.Sprintf("%c-%06d-", tag, seq)
	b := make([]byte, n)
	copy(b, head)
	fill := byte('a' + seq%26)
	for i := len(head); i < n; i++ {
		b[i] = fill
	}
	return b
}

// cwCheck verifies one data payload made by cwPayload and returns (tag, seq).
func cwCheck(p []byte) (byte, int, error) {
	if len(p) < 10 || p[1] != '-' || p[8] != '-' {
		return 0, 0, fmt.Errorf("bad head %q (len %d)", p[:min(len(p), 16)], len(p))
	}
	var seq int
	if _, err := fmt.Sscanf(string(p[2:8]), "%06d", &seq); err != nil {
		return 0, 0, err
	}
	want := byte('a' + seq%26)
	for i := 9; i < len(p); i++ {
		if p[i] != want {
			return 0, 0, fmt.Errorf("%c-%d: byte %d of %d is %q want %q (interleaved)", p[0], seq, i, len(p), p[i], want)
		}
	}
	if len(p) != cwSizes[(seq*7+int(p[0]))%len(cwSizes)] {
		return 0, 0, fmt.Errorf("%c-%d: length %d", p[0], seq, len(p))
	}
	return p[0], seq, nil
}

type cwMode struct {
	name        string
	n           int  // data messages per data writer
	ctl         int  // control frames from writer B instead of data (0 = B writes data)
	closeAtEnd  bool // B ends with WriteControl(OpClose)
	clientPing  int  // pings the client sends (server's read goroutine answers with pongs)
	graceful    bool // B sends the close frame of GracefulClose's first step (writeCloseFrame) mid-stream
	clientClose bool // the client sends a close frame early; the read goroutine echoes it
	pool        bool // WriteBufferPool (std only)
	compress    bool
	hub         bool
}

func cwHandler(m cwMode, werrs *[]error, mu *sync.Mutex, hub *Hub) Handler {
	return func(c *Conn) {
		rec := func(err error) {
			if err != nil {
				mu.Lock()
				*werrs = append(*werrs, err)
				mu.Unlock()
			}
		}
		// reader goroutine: services the client's pings (auto pong = third writer)
		rdone := make(chan struct{})
		go func() {
			defer close(rdone)
			for {
				if _, _, err := c.ReadMessage(); err != nil {
					return
				}
			}
		}()
		if m.hub {
			unreg := hub.Register(c)
			defer unreg()
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { // writer A: WriteText / WriteMessage
			defer wg.Done()
			for i := 0; i < m.n; i++ {
				p := cwPayload('A', i)
				if i%2 == 0 {
					rec(c.WriteText(p))
				} else {
					rec(c.WriteMessage(TextMessage, p))
				}
			}
		}()
		go func() { // writer B
			defer wg.Done()
			switch {
			case m.hub:
				for i := 0; i < m.n; i++ {
					_, err := hub.Broadcast(BinaryMessage, cwPayload('B', i))
					rec(err)
				}
			case m.ctl > 0:
				for i := 0; i < m.ctl; i++ {
					switch i % 3 {
					case 0:
						rec(c.WritePing([]byte(fmt.Sprintf("ping-%d", i))))
					case 1:
						rec(c.WriteControl(int(OpPing), []byte(fmt.Sprintf("ping-%d", i)), time.Now().Add(5*time.Second)))
					default:
						rec(c.WriteControl(int(OpPong), []byte(fmt.Sprintf("pong-%d", i)), time.Now().Add(5*time.Second)))
					}
				}
			default:
				for i := 0; i < m.n; i++ {
					if m.graceful && i == m.n/3 {
						// The close frame goes out while the other writer is mid-stream.
						rec(c.writeCloseFrame(CloseNormalClosure, "bye"))
					}
					if i%2 == 0 {
						rec(c.WriteBinary(cwPayload('B', i)))
					} else {
						rec(c.WriteMessage(BinaryMessage, cwPayload('B', i)))
					}
				}
			}
			if m.closeAtEnd {
				rec(c.WriteControl(int(OpClose), []byte{0x03, 0xe8, 'b', 'y', 'e'}, time.Now().Add(5*time.Second)))
			}
		}()
		wg.Wait()
		select {
		case <-rdone:
		case <-time.After(30 * time.Second):
		}
	}
}

// cwRun runs one mode against addr and returns a summary + problems.
func cwRun(t *testing.T, addr string, m cwMode) {
	t.Helper()
	cl := dialRaw(t, addr)
	defer cl.close()
	if m.compress {
		cl.upgradeWithCompression(t, "/ws")
	} else {
		cl.upgrade(t, "/ws")
	}
	var pingers sync.WaitGroup
	if m.clientPing > 0 {
		pingers.Add(1)
		go func() {
			defer pingers.Done()
			for i := 0; i < m.clientPing; i++ {
				_ = cl.writeClientFrame(true, OpPing, []byte(fmt.Sprintf("cp-%d", i)))
				time.Sleep(200 * time.Microsecond)
			}
		}()
	}
	wantData := m.n
	if m.hub || m.ctl == 0 {
		wantData = 2 * m.n
	}
	var gotA, gotB, pings, pongs, cpongs, closes, other int
	lastA, lastB := -1, -1
	problems := map[string]int{}
	_ = cl.conn.SetReadDeadline(time.Now().Add(60 * time.Second))
	readFrame := func() (bool, Opcode, []byte, error) {
		var buf [14]byte
		if _, err := io.ReadFull(cl.br, buf[:2]); err != nil {
			return false, 0, nil, err
		}
		fin := buf[0]&0x80 != 0
		op := Opcode(buf[0] & 0x0F)
		length := int64(buf[1] & 0x7F)
		switch length {
		case 126:
			if _, err := io.ReadFull(cl.br, buf[:2]); err != nil {
				return false, 0, nil, err
			}
			length = int64(uint(buf[0])<<8 | uint(buf[1]))
		case 127:
			if _, err := io.ReadFull(cl.br, buf[:8]); err != nil {
				return false, 0, nil, err
			}
			length = 0
			for _, b := range buf[:8] {
				length = length<<8 | int64(b)
			}
		}
		if length > 1<<22 {
			return false, 0, nil, fmt.Errorf("absurd length %d (framing lost)", length)
		}
		p := make([]byte, length)
		if _, err := io.ReadFull(cl.br, p); err != nil {
			return false, 0, nil, err
		}
		return fin, op, p, nil
	}
	expectCtl := m.ctl
	expectClose := m.closeAtEnd || m.graceful || m.clientClose
	sentClose := false
	for {
		done := gotA+gotB >= wantData && (m.ctl == 0 || pings+pongs >= expectCtl) && (!expectClose || closes > 0) && (m.clientPing == 0 || cpongs >= m.clientPing)
		if done {
			break
		}
		fin, op, p, err := readFrame()
		if err != nil {
			problems["read error: "+err.Error()] = 1
			break
		}
		if !fin {
			problems["unexpected fragment"]++
		}
		switch op {
		case OpText, OpBinary:
			if m.compress {
				// compressed payloads are not inspected: structure only
				gotA++
				continue
			}
			if m.clientClose && !sentClose && gotA+gotB >= 10 {
				sentClose = true
				_ = cl.writeClientFrame(true, OpClose, []byte{0x03, 0xe8, 'b', 'y', 'e'})
			}
			tag, seq, err := cwCheck(p)
			if err != nil {
				problems["corrupt data frame: "+err.Error()]++
				gotA++
				continue
			}
			switch tag {
			case 'A':
				if seq != lastA+1 {
					problems[fmt.Sprintf("A out of order %d after %d", seq, lastA)]++
				}
				lastA = seq
				gotA++
				if op != OpText {
					problems["A frame has binary opcode"]++
				}
			case 'B':
				if seq != lastB+1 {
					problems[fmt.Sprintf("B out of order %d after %d", seq, lastB)]++
				}
				lastB = seq
				gotB++
				if op != OpBinary {
					problems["B frame has text opcode"]++
				}
			}
		case OpPing:
			if !strings.HasPrefix(string(p), "ping-") {
				problems[fmt.Sprintf("corrupt ping %q", p)]++
			}
			pings++
		case OpPong:
			switch {
			case strings.HasPrefix(string(p), "pong-"):
				pongs++
			case strings.HasPrefix(string(p), "cp-"):
				cpongs++
			default:
				problems[fmt.Sprintf("corrupt pong %q", p)]++
			}
		case OpClose:
			closes++
			if string(p) != "\x03\xe8bye" {
				problems[fmt.Sprintf("corrupt close %q", p)]++
			}
		default:
			other++
		}
	}
	pingers.Wait()
	t.Logf("%s: data A=%d B=%d (want %d) ping=%d pong=%d echo-pongs=%d close=%d other=%d problems=%v", m.name, gotA, gotB, wantData, pings, pongs, cpongs, closes, other, problems)
	if len(problems) > 0 {
		t.Errorf("%s: %v", m.name, problems)
	}
}

func cwModes() []cwMode {
	return []cwMode{
		{name: "data+data", n: 150},
		{name: "data+control", n: 150, ctl: 150},
		{name: "data+close", n: 150, closeAtEnd: true},
		{name: "data+closeFrame", n: 150, graceful: true},
		{name: "data+clientClose", n: 150, clientClose: true},
		{name: "data+data+clientPings", n: 150, clientPing: 150},
		{name: "hub+direct", n: 100, hub: true},
		{name: "compress", n: 100, compress: true},
	}
}

func cwServe(t *testing.T, start func(testing.TB, Config) (string, func()), m cwMode) {
	var mu sync.Mutex
	var werrs []error
	hub := NewHub(HubConfig{})
	cfg := Config{Handler: cwHandler(m, &werrs, &mu, hub), EnableCompression: m.compress}
	if m.pool {
		cfg.WriteBufferPool = &cwPool{}
	}
	addr, shutdown := start(t, cfg)
	defer shutdown()
	cwRun(t, addr, m)
	mu.Lock()
	defer mu.Unlock()
	if len(werrs) > 0 {
		t.Errorf("%s: write errors: %v", m.name, werrs[:min(3, len(werrs))])
	}
}

func TestConcurrentWritersStd(t *testing.T) {
	for _, m := range cwModes() {
		t.Run(m.name, func(t *testing.T) { cwServe(t, startServer, m) })
	}
}

// The pooled-writer variants (Config.WriteBufferPool, std only).
func TestConcurrentWritersStdPool(t *testing.T) {
	for _, m := range []cwMode{
		{name: "pool:data+data", n: 150, pool: true},
		{name: "pool:data+ping", n: 150, ctl: 150, pool: true},
		{name: "pool:data+clientPings", n: 150, clientPing: 150, pool: true},
		{name: "pool:data+closeFrame", n: 150, graceful: true, pool: true},
		{name: "pool:data+clientClose", n: 150, clientClose: true, pool: true},
	} {
		t.Run(m.name, func(t *testing.T) { cwServe(t, startServer, m) })
	}
}
