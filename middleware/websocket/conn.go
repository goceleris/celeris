package websocket

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/goceleris/celeris"
)

const (
	defaultReadBufSize  = 4096
	defaultWriteBufSize = 4096
	defaultReadLimit    = 64 * 1024 * 1024 // 64MB
	closeTimeout        = 5 * time.Second
)

// MessageType is the type of a WebSocket message.
type MessageType = Opcode

const (
	// TextMessage denotes a UTF-8 text message.
	TextMessage = OpText
	// BinaryMessage denotes a binary message.
	BinaryMessage = OpBinary
)

// Conn represents a WebSocket connection.
//
// Any number of goroutines may call the write methods ([Conn.WriteMessage],
// [Conn.WriteText], [Conn.WriteBinary], [Conn.WriteJSON],
// [Conn.WritePreparedMessage], [Conn.WritePing], [Conn.WriteControl], and
// the [Hub] broadcasts) at the same time, because each message or control
// frame is written whole under a per-connection lock, so frames never
// interleave; the order between goroutines is not defined. One goroutine may
// read while others write. The exception is [Conn.NextWriter], which builds
// one message from several writes: only one writer may be open at a time
// (a second NextWriter returns an error), and while it is open
// [Conn.WriteMessage] and [Conn.WritePreparedMessage] return an error and
// only control frames go out. Reading is not safe for multiple goroutines:
// use one reader. [Conn.GracefulClose] reads until the peer's close frame, so
// it is a reader: call it from the reading goroutine, or from a writer
// goroutine send [Conn.WriteControl] with [OpClose] and let the reader see the
// peer's close.
type Conn struct {
	conn net.Conn
	br   *bufio.Reader
	bw   *bufio.Writer

	ctx      context.Context
	cancel   context.CancelFunc
	localsMu sync.RWMutex
	locals   map[string]any

	// Read state.
	readHdr        frameHeader // reusable frame header (avoids heap alloc)
	readBuf        []byte      // reusable read buffer for frame headers
	readPayload    []byte      // reusable payload buffer (grows as needed)
	readLimit      int64
	readFrag       Opcode        // opcode of first frame in fragmented message
	readFragBuf    []byte        // accumulated fragmented payload
	readCompressed bool          // true if current message had RSV1 (compressed)
	readUTF8       utf8Stream    // incremental UTF-8 validator (fragmented text messages)
	idleTimeout    time.Duration // auto read deadline; 0 = disabled

	// Compression state.
	compressEnabled   bool // permessage-deflate negotiated
	compressDisabled  bool // write compression toggled off at runtime
	compressLevel     int  // flate compression level
	compressThreshold int  // minimum payload size for compression

	// Write state.
	writeHdr    [maxHeaderSize]byte // reusable frame header buffer
	writeSem    chan struct{}       // channel-based mutex (buffered 1, gorilla pattern)
	fragWriting atomic.Bool         // true while NextWriter is active
	writePool   BufferPool          // optional: pool *bufio.Writer between connections (hijack path only)
	bwDst       io.Writer           // underlying writer for bw (net.Conn or engineWriter)
	bwPooled    bool                // true when bw was borrowed from writePool and must be Put back

	// Close state.
	closeMu   sync.Mutex
	closeSent atomic.Bool
	closeErr  error // result of the first close frame write; guarded by the write lock
	closeRecv bool
	closed    atomic.Bool

	// Engine-integrated state (native engines only — std uses raw net.Conn).
	engine        bool         // true when using engine-integrated I/O
	engineReader  *chanReader  // non-nil for engine path; receives chunks from event loop
	engineWriteFn func([]byte) // non-nil for engine path; routes writes through guarded writeFn
	writeErr      atomic.Value // engine-reported I/O error (sticky); read by Write
	writeErrMu    sync.Mutex   // serializes setWriteErr; never taken on the write path

	// Sticky idle deadline (engine path). Updated after each successful read,
	// honored by the engine's checkTimeouts sweep via SetWSIdleDeadline.
	idleDeadlineFn func(int64) // installed in setupConn for engine path; nil otherwise

	// Callbacks.
	pingHandler  func(data []byte) error
	pongHandler  func(data []byte) error
	closeHandler func(code int, text string) error

	// Captured from celeris.Context at upgrade time.
	params  [][2]string
	query   [][2]string
	headers [][2]string

	subprotocol string

	// remote is the peer's address on the engine path, which has no
	// net.Conn to ask: built at upgrade from the Context's RemoteAddr
	// (celeris#721). Nil on the hijack path, where RemoteAddr asks conn.
	remote net.Addr

	// cachedIP holds the parsed peer IP (host part of RemoteAddr), set once
	// in setupConn so IP only reads it.
	cachedIP string
}

// newConn creates a Conn from a raw net.Conn (hijack path — used by std engine).
func newConn(ctx context.Context, cancel context.CancelFunc, c net.Conn, readBufSize, writeBufSize int) *Conn {
	if readBufSize <= 0 {
		readBufSize = defaultReadBufSize
	}
	if writeBufSize <= 0 {
		writeBufSize = defaultWriteBufSize
	}
	ws := &Conn{
		conn:      c,
		br:        bufio.NewReaderSize(c, readBufSize),
		bwDst:     c,
		bw:        bufio.NewWriterSize(c, writeBufSize),
		ctx:       ctx,
		cancel:    cancel,
		readBuf:   make([]byte, maxHeaderSize),
		readLimit: defaultReadLimit,
	}
	ws.writeSem = make(chan struct{}, 1)
	ws.writeSem <- struct{}{}
	ws.pingHandler = ws.defaultPingHandler
	return ws
}

// newEngineConn creates a Conn using engine-integrated I/O: reads come from
// a chanReader fed by the event loop, writes go through the engine's
// write buffer via writeFn. The connection is detached from the engine's
// HTTP parser at this point.
func newEngineConn(ctx context.Context, cancel context.CancelFunc, reader *chanReader, writeFn func([]byte),
	readBufSize int) *Conn {
	if readBufSize <= 0 {
		readBufSize = defaultReadBufSize
	}
	ws := &Conn{
		ctx:           ctx,
		cancel:        cancel,
		readBuf:       make([]byte, maxHeaderSize),
		readLimit:     defaultReadLimit,
		engine:        true,
		engineReader:  reader,
		engineWriteFn: writeFn,
	}
	ws.br = bufio.NewReaderSize(reader, readBufSize)
	ew := &engineWriter{conn: ws}
	ws.bwDst = ew
	ws.bw = bufio.NewWriterSize(ew, defaultWriteBufSize)
	ws.writeSem = make(chan struct{}, 1)
	ws.writeSem <- struct{}{}
	ws.pingHandler = ws.defaultPingHandler
	return ws
}

// engineWriter wraps the engine's writeFn as an io.Writer. It checks the
// Conn's sticky writeErr (populated by the engine via H1State.OnError) so
// that subsequent Writes after an engine-side I/O failure return the real
// cause instead of a generic ErrWriteClosed.
type engineWriter struct {
	conn *Conn
}

// storedWriteErr boxes the engine-reported error so Conn.writeErr (an
// atomic.Value) always holds ONE concrete type. The engine surfaces errors of
// varying concrete types via OnError (errPeerClosed, syscall errors,
// ErrWriteClosed, …); storing them directly panics atomic.Value with "store of
// inconsistently typed value" on the second differing type. Boxing keeps the
// stored dynamic type constant.
type storedWriteErr struct{ err error }

// errWriteRefused is what a write returns once the engine has refused the
// connection's output: the peer stopped reading and more than the engine's
// limit (64 MiB) was unsent, so it dropped a write and is closing the
// connection. It wraps [celeris.ErrStreamRefused], the error a StreamWriter or
// an SSE client gets for the same refusal, and [ErrWriteClosed], which is what
// a write on the closed connection returns: errors.Is matches both. The write
// that was refused returned nil (the engine's write hook has no error return);
// the next write returns this, and so does every one after it, before and after
// the engine has finished the close.
var errWriteRefused = fmt.Errorf("%w: %w", ErrWriteClosed, celeris.ErrStreamRefused)

// setWriteErr records the engine's error for the writes that follow and
// returns the error the writes will return: the engine's refusal as
// errWriteRefused, and a refusal once recorded is kept: a later error (the
// peer's reset while the connection is closing, a failed send of the queue it
// still flushes) does not replace it, so that every write after the refusal
// returns it. Called from the engine's OnError, never on the write path.
func (c *Conn) setWriteErr(err error) error {
	if errors.Is(err, celeris.ErrStreamRefused) {
		err = errWriteRefused
	}
	c.writeErrMu.Lock()
	defer c.writeErrMu.Unlock()
	if v := c.writeErr.Load(); v != nil && v.(storedWriteErr).err == errWriteRefused {
		return errWriteRefused
	}
	c.writeErr.Store(storedWriteErr{err})
	return err
}

// closedErr is the error of a write that finds the connection closed:
// [ErrWriteClosed], or the refusal that closed it (errWriteRefused), so that a
// write that comes after the engine finished the close returns the same error
// as one that came before. It is read on the closed path only, and kept out of
// line so that the write functions' fast path is the code it was.
//
//go:noinline
func (c *Conn) closedErr() error {
	if v := c.writeErr.Load(); v != nil && v.(storedWriteErr).err == errWriteRefused {
		return errWriteRefused
	}
	return ErrWriteClosed
}

func (w *engineWriter) Write(p []byte) (int, error) {
	if v := w.conn.writeErr.Load(); v != nil {
		return 0, v.(storedWriteErr).err
	}
	if w.conn.closed.Load() {
		return 0, ErrWriteClosed
	}
	if w.conn.engineWriteFn == nil {
		// Conn was constructed pre-Detach (race-window safety in
		// tryEngineUpgrade); the WS handler must not write before
		// setRawWrite has been called.
		return 0, ErrWriteClosed
	}
	w.conn.engineWriteFn(p)
	return len(p), nil
}

// setRawWrite finishes wiring the engine raw-write function into the
// Conn. Used by tryEngineUpgrade to install the engine-provided rawWrite
// AFTER OnError is registered, so a pre-Detach race cannot lose errors.
func (c *Conn) setRawWrite(fn func([]byte)) {
	c.engineWriteFn = fn
}

func (c *Conn) lockWrite()   { <-c.writeSem }
func (c *Conn) unlockWrite() { c.writeSem <- struct{}{} }

// getWriter returns the bufio.Writer for writing frames. When a
// WriteBufferPool is configured (hijack path only), the writer is
// borrowed from the pool with Reset(c.bwDst) so no allocation happens
// on the steady-state path. The engine path always uses the per-conn
// bufio.Writer because the engine itself pools its write buffer
// (cs.writeBuf) — there is no benefit to a second pooling layer.
//
// The borrow is sticky: the borrowed writer is held across successive
// getWriter calls within the same write-lock epoch, so the streaming
// messageWriter (which calls getWriter on every frame and putWriter
// only on Close) does not leak pool entries. Must be called under the
// write lock.
func (c *Conn) getWriter() {
	if c.writePool == nil || c.engine {
		return
	}
	if c.bwPooled {
		return
	}
	c.bw = c.writePool.Get(c.bwDst)
	c.bwPooled = true
}

// putWriter returns a borrowed pool writer. No-op when no pool is
// configured, on the engine path, or when the current bw is not pooled.
// Must be called under the write lock, after Flush. The per-conn bw is
// restored to nil so the next getWriter borrows fresh. A caller that defers
// putWriter must register it after the deferred unlockWrite, so that it runs
// before the lock is released.
func (c *Conn) putWriter() {
	if c.writePool == nil || c.engine || !c.bwPooled {
		return
	}
	c.writePool.Put(c.bw)
	c.bw = nil
	c.bwPooled = false
}

// readFrameFast attempts to read an entire frame from the bufio buffer with
// minimal function calls. Falls back to the multi-call path for large frames
// or when the bufio buffer doesn't have enough data.
func (c *Conn) readFrameFast() (payload []byte, err error) {
	h := &c.readHdr

	// Peek 2 bytes to determine frame header size.
	hdr, err := c.br.Peek(2)
	if err != nil {
		// Fall back to io.ReadFull for partial data.
		return c.readFrameSlow()
	}

	b0, b1 := hdr[0], hdr[1]
	h.Fin = b0&0x80 != 0
	h.RSV1 = b0&0x40 != 0
	h.RSV2 = b0&0x20 != 0
	h.RSV3 = b0&0x10 != 0
	h.Opcode = Opcode(b0 & 0x0F)
	h.Masked = b1&0x80 != 0
	payLen := int64(b1 & 0x7F)

	// Calculate total header size needed.
	headerSize := 2
	switch payLen {
	case 126:
		headerSize += 2
	case 127:
		headerSize += 8
	}
	if h.Masked {
		headerSize += 4
	}

	// For small frames: try to peek header + payload in one call.
	//
	// Uncompressed text (first frame or continuation of a text fragment)
	// bypasses the all-at-once peek path so readFrameSlow can validate
	// UTF-8 incrementally as bufio returns each TCP chunk. Without this,
	// a frame split across multiple TCP writes would only be validated
	// after the final chunk arrived (Autobahn 6.4.3/4 NON-STRICT).
	opcodeText := h.Opcode == OpText || (h.Opcode == OpContinuation && c.readFrag == OpText)
	if opcodeText && !h.RSV1 && !c.readCompressed {
		return c.readFrameSlow()
	}

	totalSize := headerSize + int(payLen)
	if payLen < 126 && totalSize <= 4096 {
		// Try to get the entire frame in one peek.
		buf, err := c.br.Peek(totalSize)
		if err == nil {
			// Parse everything inline from the peeked buffer.
			pos := 2
			if h.Masked {
				copy(h.Mask[:], buf[pos:pos+4])
				pos += 4
			}
			h.Length = payLen

			// Validate.
			if err := validateFrameHeader(h, c.compressEnabled); err != nil {
				_, _ = c.br.Discard(totalSize)
				c.writeCloseProtocol(CloseProtocolError, err.Error())
				return nil, err
			}
			if !h.Masked {
				_, _ = c.br.Discard(totalSize)
				c.writeCloseProtocol(CloseProtocolError, "unmasked client frame")
				return nil, ErrProtocol
			}
			if h.Length > c.readLimit {
				_, _ = c.br.Discard(totalSize)
				c.writeCloseProtocol(CloseMessageTooBig, "message too large")
				return nil, ErrReadLimit
			}

			// Copy payload into reusable buffer and unmask.
			n := int(payLen)
			if cap(c.readPayload) < n {
				c.readPayload = make([]byte, n)
			}
			payload = c.readPayload[:n]
			copy(payload, buf[pos:pos+n])
			maskBytes(h.Mask, payload)

			_, _ = c.br.Discard(totalSize)
			return payload, nil
		}
		// Peek failed — not enough data buffered. Fall through to slow path.
	}

	return c.readFrameSlow()
}

// readFrameSlow reads a frame using multiple io.ReadFull calls (for large
// frames or when the fast peek path fails).
//
// For uncompressed text data — first text frame or a continuation of a
// text fragmented message — the payload is consumed in bufio-sized
// chunks and validated incrementally via readUTF8. This lets us fail
// fast on a TCP-chopped frame (Autobahn 6.4.3/6.4.4 strict behavior):
// the invalid byte sequence is rejected the moment it arrives rather
// than after the entire frame has been buffered.
func (c *Conn) readFrameSlow() ([]byte, error) {
	h := &c.readHdr
	if err := readFrameHeader(c.br, c.readBuf, h); err != nil {
		return nil, err
	}
	if err := validateFrameHeader(h, c.compressEnabled); err != nil {
		c.writeCloseProtocol(CloseProtocolError, err.Error())
		return nil, err
	}
	if !h.Masked {
		c.writeCloseProtocol(CloseProtocolError, "unmasked client frame")
		return nil, ErrProtocol
	}
	if h.Length > c.readLimit {
		c.writeCloseProtocol(CloseMessageTooBig, "message too large")
		return nil, ErrReadLimit
	}
	n := int(h.Length)
	if cap(c.readPayload) < n {
		c.readPayload = make([]byte, n)
	}
	payload := c.readPayload[:n]

	streamValidate := !h.RSV1 && !c.readCompressed &&
		(h.Opcode == OpText || (h.Opcode == OpContinuation && c.readFrag == OpText))
	if streamValidate {
		if h.Opcode == OpText {
			c.readUTF8.reset()
		}
		pos := 0
		for pos < n {
			got, err := c.br.Read(payload[pos:n])
			if err != nil {
				return nil, err
			}
			if got == 0 {
				continue
			}
			maskBytesOffset(h.Mask, payload[pos:pos+got], pos)
			final := (pos+got == n) && h.Fin
			if !c.readUTF8.feed(payload[pos:pos+got], final) {
				c.writeCloseProtocol(CloseInvalidPayload, "invalid UTF-8")
				return nil, ErrInvalidUTF8
			}
			pos += got
		}
		return payload, nil
	}

	if _, err := io.ReadFull(c.br, payload); err != nil {
		return nil, err
	}
	maskBytes(h.Mask, payload)
	return payload, nil
}

// ReadMessage reads the next complete message from the connection.
// Returns the message type and an owned copy of the payload. The returned
// slice is safe to retain, pass to other goroutines, or store.
//
// For zero-allocation reads (advanced usage), use [Conn.ReadMessageReuse].
func (c *Conn) ReadMessage() (MessageType, []byte, error) {
	mt, data, err := c.ReadMessageReuse()
	if err != nil {
		return 0, nil, err
	}
	// Return an owned copy so the caller can safely retain it.
	owned := make([]byte, len(data))
	copy(owned, data)
	return mt, owned, nil
}

// ReadMessageReuse reads the next complete message from the connection.
// The returned byte slice is reused across calls and is only valid until
// the next call to ReadMessageReuse or ReadMessage.
//
// Use this for zero-allocation reads when you process each message
// immediately without retaining the slice.
func (c *Conn) ReadMessageReuse() (MessageType, []byte, error) {
	for {
		// Apply idle timeout before blocking on read.
		// Std (hijack) path: net.Conn.SetReadDeadline.
		// Engine path: extend the engine's idle deadline via SetWSIdleDeadline.
		if c.idleTimeout > 0 {
			deadline := time.Now().Add(c.idleTimeout)
			if c.conn != nil {
				_ = c.conn.SetReadDeadline(deadline)
			}
			if c.idleDeadlineFn != nil {
				c.idleDeadlineFn(deadline.UnixNano())
			}
		}

		// Fast path: try to read the entire frame from the bufio buffer
		// with a single Peek, avoiding multiple io.ReadFull calls.
		payload, err := c.readFrameFast()
		if err != nil {
			return 0, nil, err
		}
		h := &c.readHdr

		// Handle control frames.
		if h.Opcode.IsControl() {
			if err := c.handleControl(h.Opcode, payload); err != nil {
				return 0, nil, err
			}
			continue
		}

		// Handle data frames with fragmentation (loop-based, no recursion).
		if h.Opcode != OpContinuation {
			// New data frame while fragmentation is in progress → protocol error.
			if c.readFrag != 0 {
				c.writeCloseProtocol(CloseProtocolError, "interleaved data frame")
				return 0, nil, ErrProtocol
			}
			// Track whether this message is compressed (RSV1 on first frame).
			c.readCompressed = h.RSV1

			if h.Fin {
				// Single unfragmented message.
				if c.readCompressed {
					var err error
					payload, err = decompressMessage(payload, c.readLimit)
					if err != nil {
						if err == ErrReadLimit {
							c.writeCloseProtocol(CloseMessageTooBig, "decompressed message too large")
						} else {
							c.writeCloseProtocol(CloseProtocolError, "decompression error")
						}
						return 0, nil, err
					}
					// Compressed text is validated post-decompression; the
					// streaming UTF-8 pass in readFrameSlow only sees
					// raw DEFLATE bytes and is therefore skipped for
					// RSV1 frames.
					if h.Opcode == OpText && !utf8.Valid(payload) {
						c.writeCloseProtocol(CloseInvalidPayload, "invalid UTF-8")
						return 0, nil, ErrInvalidUTF8
					}
				}
				// Uncompressed text was already streaming-validated in
				// readFrameSlow; no redundant scan here.
				return h.Opcode, payload, nil
			}
			// Start of fragmented message. Uncompressed text is validated
			// incrementally by readFrameSlow as each TCP chunk arrives
			// (strict fail-fast behavior for Autobahn 6.4.x); compressed
			// text defers validation to post-decompression.
			c.readFrag = h.Opcode
			c.readFragBuf = append(c.readFragBuf[:0], payload...)
			continue // read next frame
		}

		// Continuation frame.
		if c.readFrag == 0 {
			c.writeCloseProtocol(CloseProtocolError, "unexpected continuation")
			return 0, nil, ErrProtocol
		}

		if int64(len(c.readFragBuf))+int64(len(payload)) > c.readLimit {
			c.writeCloseProtocol(CloseMessageTooBig, "message too large")
			return 0, nil, ErrReadLimit
		}
		c.readFragBuf = append(c.readFragBuf, payload...)

		if !h.Fin {
			continue // more fragments coming
		}

		// Final fragment — assemble complete message.
		op := c.readFrag
		c.readFrag = 0
		msg := append([]byte(nil), c.readFragBuf...)
		c.readFragBuf = c.readFragBuf[:0]

		// Decompress fragmented message if RSV1 was set on first frame.
		if c.readCompressed {
			var derr error
			msg, derr = decompressMessage(msg, c.readLimit)
			if derr != nil {
				if derr == ErrReadLimit {
					c.writeCloseProtocol(CloseMessageTooBig, "decompressed message too large")
				} else {
					c.writeCloseProtocol(CloseProtocolError, "decompression error")
				}
				return 0, nil, derr
			}
		}

		// Uncompressed text was validated incrementally via readUTF8 above;
		// the final feed(...,Fin=true) already enforced no trailing
		// truncation. Compressed text needs a post-decompression pass.
		if op == OpText && c.readCompressed && !utf8.Valid(msg) {
			c.writeCloseProtocol(CloseInvalidPayload, "invalid UTF-8")
			return 0, nil, ErrInvalidUTF8
		}

		return op, msg, nil
	}
}

func (c *Conn) handleControl(op Opcode, payload []byte) error {
	switch op {
	case OpPing:
		if c.pingHandler != nil {
			return c.pingHandler(payload)
		}
		return c.writePong(payload)
	case OpPong:
		if c.pongHandler != nil {
			return c.pongHandler(payload)
		}
		return nil
	case OpClose:
		return c.handleCloseFrame(payload)
	}
	return nil
}

func (c *Conn) handleCloseFrame(payload []byte) error {
	c.closeMu.Lock()
	c.closeRecv = true
	c.closeMu.Unlock()

	code, text, err := parseClosePayload(payload)
	if err != nil {
		code = CloseProtocolError
		text = err.Error()
	}

	if c.closeHandler != nil {
		return c.closeHandler(code, text)
	}

	// Default: echo close frame back. RFC 6455 §7.4.1 reserves 1005/1006
	// as status-code sentinels that MUST NOT appear on the wire, so when
	// the peer sent an empty-payload close we echo an empty-payload close
	// (writeCloseFrame treats code==0 as "no payload").
	if !c.closeSent.Load() {
		if len(payload) == 0 {
			_ = c.writeCloseFrame(0, "")
		} else {
			_ = c.writeCloseFrame(code, text)
		}
	}
	return &CloseError{Code: code, Text: text}
}

func (c *Conn) defaultPingHandler(data []byte) error {
	return c.writePong(data)
}

// WriteMessage writes a complete message to the connection.
//
// On the native engines a peer that stops reading is refused at the engine's
// unsent limit (64 MiB): the engine drops the write that finds that much
// unsent and closes the connection. That write returns nil, because the
// engine's write hook has no error return; the next write, and every one after
// it, returns an error that wraps [celeris.ErrStreamRefused] (the error a
// StreamWriter or an SSE client gets) and [ErrWriteClosed], so errors.Is
// matches both, and a [Conn.ReadMessage] in progress returns it too.
// If compression is negotiated and the payload exceeds the compression
// threshold, the message is compressed transparently. Compression runs
// before the write lock is taken so that ping/pong control frames can
// interleave with large compressed data writes.
func (c *Conn) WriteMessage(messageType MessageType, data []byte) error {
	if c.closed.Load() {
		return c.closedErr()
	}
	if c.fragWriting.Load() {
		return errors.New("websocket: cannot call WriteMessage while NextWriter is active")
	}

	// Compress data frames if compression is negotiated and payload is
	// large enough. This intentionally runs OUTSIDE the write lock so
	// concurrent control frames can interleave during expensive deflates.
	compressed := false
	var pooled *compressBuf
	if c.compressEnabled && !c.compressDisabled && messageType.IsData() && len(data) >= c.compressThreshold {
		pooled = acquireCompressBuf()
		if err := compressMessage(pooled, data, c.compressLevel); err == nil {
			// Only use compressed version if it's actually smaller.
			if len(pooled.data) < len(data) {
				data = pooled.data
				compressed = true
			}
		}
		// Release pool buffer after we're done with it (deferred so the
		// data slice remains valid for the duration of the write).
		defer releaseCompressBuf(pooled)
	}

	c.lockWrite()
	defer c.unlockWrite()
	c.getWriter()
	defer c.putWriter()

	if c.closed.Load() {
		return c.closedErr()
	}
	// Tested again under the lock: a NextWriter opened since the check above
	// has fragments on the wire, and a whole message must not land between them.
	if c.fragWriting.Load() {
		return errors.New("websocket: cannot call WriteMessage while NextWriter is active")
	}

	// Build frame header byte 0.
	b0 := byte(0x80) | byte(messageType&0x0F) // FIN + opcode
	if compressed {
		b0 |= 0x40 // RSV1 = compressed
	}

	// Fast path: small uncompressed frames.
	length := len(data)
	if length <= 125 {
		pos := 0
		c.writeHdr[pos] = b0
		pos++
		c.writeHdr[pos] = byte(length)
		pos++
		if _, err := c.bw.Write(c.writeHdr[:pos]); err != nil {
			return err
		}
		if length > 0 {
			if _, err := c.bw.Write(data); err != nil {
				return err
			}
		}
		return c.bw.Flush()
	}

	// General path with custom b0 for RSV1.
	err := writeFrameRaw(c.bw, b0, data, c.writeHdr[:])
	if err != nil {
		return err
	}
	return c.bw.Flush()
}

// WriteText writes a text message.
func (c *Conn) WriteText(data []byte) error {
	return c.WriteMessage(TextMessage, data)
}

// WriteBinary writes a binary message.
func (c *Conn) WriteBinary(data []byte) error {
	return c.WriteMessage(BinaryMessage, data)
}

// WriteJSON marshals v as JSON and writes it as a text message.
func (c *Conn) WriteJSON(v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.WriteMessage(TextMessage, data)
}

// ReadJSON reads the next message and unmarshals it from JSON.
func (c *Conn) ReadJSON(v any) error {
	_, data, err := c.ReadMessageReuse()
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}

// WritePing sends a ping control frame. The payload must be <= 125 bytes.
// Use this with [Conn.SetPongHandler] to implement keepalive.
func (c *Conn) WritePing(data []byte) error {
	c.lockWrite()
	defer c.unlockWrite()
	c.getWriter()
	defer c.putWriter()
	if c.closed.Load() {
		return c.closedErr()
	}
	err := writeFrame(c.bw, true, OpPing, data, c.writeHdr[:])
	if err != nil {
		return err
	}
	return c.bw.Flush()
}

// WriteControl sends a control frame with a per-frame deadline. It can be
// called concurrently with [Conn.NextWriter] — the channel-based write
// semaphore is acquired with the deadline, returning [ErrWriteTimeout] if
// it cannot be obtained in time.
//
// On the std (hijack) path the deadline is also applied to the underlying
// net.Conn via SetWriteDeadline so that a slow peer cannot indefinitely
// block the actual flush. On the engine path the write goes into the
// engine's per-connection write buffer (cs.writeBuf) and never blocks at
// the syscall level, so only the lock-acquisition deadline applies.
//
// messageType must be a control opcode ([OpClose], [OpPing], [OpPong]).
// data must be <= 125 bytes.
//
// A connection sends at most one close frame. A WriteControl with [OpClose]
// when a close frame has already been written (an earlier call,
// [Conn.GracefulClose], or the echo of the peer's close) sends nothing and
// returns what that first write returned: nil, or its error, so a close that
// failed to go out is not reported as sent. Data frames written after a close
// frame are not refused.
func (c *Conn) WriteControl(messageType int, data []byte, deadline time.Time) error {
	op := Opcode(messageType)
	if !op.IsControl() {
		return errors.New("websocket: WriteControl requires a control opcode")
	}
	if len(data) > maxControlPayload {
		return ErrControlTooLarge
	}
	if c.closed.Load() {
		return c.closedErr()
	}

	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()

	// Acquire write lock with timeout (channel-based, no spin-wait).
	select {
	case <-c.writeSem:
		defer c.unlockWrite()
		c.getWriter()
		defer c.putWriter()
	case <-timer.C:
		return ErrWriteTimeout
	}

	// Std (hijack) path: pin the deadline to the underlying socket so a
	// blocked flush actually fails fast. Restore the previous (zero)
	// deadline on return so subsequent writes are unaffected.
	if c.conn != nil {
		_ = c.conn.SetWriteDeadline(deadline)
		defer func() { _ = c.conn.SetWriteDeadline(time.Time{}) }()
	}

	if op == OpClose && c.closeSent.Swap(true) {
		return c.closeErr // a close frame was already tried: no second one, same result
	}
	err := writeFrame(c.bw, true, op, data, c.writeHdr[:])
	if err == nil {
		err = c.bw.Flush()
	}
	if op == OpClose {
		c.closeErr = err
	}
	return err
}

func (c *Conn) writePong(data []byte) error {
	c.lockWrite()
	defer c.unlockWrite()
	c.getWriter()
	defer c.putWriter()
	if c.closed.Load() {
		return c.closedErr()
	}
	err := writeFrame(c.bw, true, OpPong, data, c.writeHdr[:])
	if err != nil {
		return err
	}
	return c.bw.Flush()
}

func (c *Conn) writeCloseFrame(code int, text string) error {
	c.lockWrite()
	defer c.unlockWrite()
	c.getWriter()
	defer c.putWriter()
	if c.closeSent.Swap(true) {
		return c.closeErr // a close frame was already tried: no second one, same result
	}
	err := writeCloseFrame(c.bw, code, text, c.writeHdr[:])
	if err == nil {
		err = c.bw.Flush()
	}
	c.closeErr = err
	return err
}

func (c *Conn) writeCloseProtocol(code int, text string) {
	_ = c.writeCloseFrame(code, text)
}

// GracefulClose sends a close frame and waits for the peer's response.
//
// It reads until the peer's close frame arrives, so it is a reader: call it
// from the goroutine that reads, never while another goroutine reads the
// connection. From a writer goroutine use [Conn.WriteControl] with [OpClose]
// instead and let the reader see the peer's close frame.
//
// On the hijack path the deadline is enforced via net.Conn.SetReadDeadline.
// On the engine path (chanReader-backed reads) net.Conn is nil, so a
// time.AfterFunc closes the engineReader to unblock ReadMessageReuse if
// the peer never sends its close frame.
func (c *Conn) GracefulClose(code int, text string) error {
	err := c.writeCloseFrame(code, text)
	if err != nil {
		return c.Close()
	}
	deadline := time.Now().Add(closeTimeout)
	if c.conn != nil {
		_ = c.conn.SetReadDeadline(deadline)
	}
	var watchdog *time.Timer
	if c.engineReader != nil {
		watchdog = time.AfterFunc(closeTimeout, func() {
			c.engineReader.closeWith(io.EOF)
		})
		// Engine path also asks the engine's idle sweep to close the
		// connection on schedule; redundant with the watchdog but cheap.
		if c.idleDeadlineFn != nil {
			c.idleDeadlineFn(deadline.UnixNano())
		}
	}
	// Read until we get the close response or deadline.
	for {
		_, _, rerr := c.ReadMessageReuse()
		if rerr != nil {
			break
		}
	}
	if watchdog != nil {
		watchdog.Stop()
	}
	return c.Close()
}

// Close closes the underlying connection.
//
// On the engine path (net.Conn unavailable), Close asks the engine to
// drop the FD on its next idle sweep by setting the WS idle deadline to
// the past. This is the server-side TCP close that RFC 6455 §7.1.1 and
// Autobahn 7.7.x (requireClean=True) require after the close handshake —
// without it the peer waits indefinitely for the server FIN. The
// underlying drain order (drainDetachQueue → flush writes → checkTimeouts
// → closeConn) guarantees any buffered close-frame echo reaches the wire
// before the FD is shut down.
func (c *Conn) Close() error {
	c.closeMu.Lock()
	defer c.closeMu.Unlock()
	if c.closed.Load() {
		return nil
	}
	c.closed.Store(true)
	c.cancel()
	if c.engineReader != nil {
		c.engineReader.closeWith(io.EOF)
	}
	if c.conn != nil {
		return c.conn.Close()
	}
	if c.idleDeadlineFn != nil {
		c.idleDeadlineFn(1)
	}
	return nil
}

// NetConn returns the underlying net.Conn.
func (c *Conn) NetConn() net.Conn { return c.conn }

// Context returns the connection's context, cancelled when closed.
func (c *Conn) Context() context.Context { return c.ctx }

// Subprotocol returns the negotiated subprotocol, or "" if none.
func (c *Conn) Subprotocol() string { return c.subprotocol }

// RemoteAddr returns the peer's network address. On every engine it is the
// address of the TCP peer that sent the upgrade request (a *net.TCPAddr for
// an IP peer); nil only when the engine did not report one.
func (c *Conn) RemoteAddr() net.Addr {
	if c.conn == nil {
		return c.remote
	}
	return c.conn.RemoteAddr()
}

// LocalAddr returns the local network address, if known. On epoll and
// io_uring it is not known (nil): the engine path has no net.Conn, and the
// upgrade request does not carry the local address.
func (c *Conn) LocalAddr() net.Addr {
	if c.conn == nil {
		return nil
	}
	return c.conn.LocalAddr()
}

// BackpressureDropped returns the number of inbound chunks dropped because
// the engine-path read buffer overflowed despite TCP-level backpressure.
// Should be 0 in healthy operation. Returns 0 on the std (hijack) path,
// where backpressure is handled directly by the kernel TCP stack.
func (c *Conn) BackpressureDropped() uint64 {
	if c.engineReader == nil {
		return 0
	}
	return c.engineReader.Dropped()
}

// IP returns the remote IP address (without port). It is computed once, at
// upgrade, so per-message log loops don't re-parse RemoteAddr().String() on
// every iteration, and IP only reads: the read and the write goroutine may
// both call it (an IP cached on the first call was a data race between
// them).
func (c *Conn) IP() string {
	if c.cachedIP != "" {
		return c.cachedIP
	}
	return ipOf(c.RemoteAddr())
}

// ipOf returns addr's host part, or the whole address when it has no port.
func ipOf(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return host
}

// Locals returns a per-connection value. Safe for concurrent use.
func (c *Conn) Locals(key string) any {
	c.localsMu.RLock()
	defer c.localsMu.RUnlock()
	if c.locals == nil {
		return nil
	}
	return c.locals[key]
}

// SetLocals stores a per-connection value. Safe for concurrent use.
func (c *Conn) SetLocals(key string, val any) {
	c.localsMu.Lock()
	defer c.localsMu.Unlock()
	if c.locals == nil {
		c.locals = make(map[string]any, 4)
	}
	c.locals[key] = val
}

// Param returns a URL route parameter captured at upgrade time: a named
// parameter (":room") or a catch-all ("*path") of the matched route.
func (c *Conn) Param(key string) string {
	for _, p := range c.params {
		if p[0] == key {
			return p[1]
		}
	}
	return ""
}

// Query returns a query parameter captured at upgrade time.
func (c *Conn) Query(key string) string {
	for _, q := range c.query {
		if q[0] == key {
			return q[1]
		}
	}
	return ""
}

// Header returns a request header captured at upgrade time.
func (c *Conn) Header(key string) string {
	for _, h := range c.headers {
		if h[0] == key {
			return h[1]
		}
	}
	return ""
}

// SetReadLimit sets the maximum message size in bytes. The default is 64MB.
func (c *Conn) SetReadLimit(limit int64) { c.readLimit = limit }

// SetReadDeadline sets the deadline for future reads.
// Returns nil on engine-integrated connections where deadlines are not supported.
func (c *Conn) SetReadDeadline(t time.Time) error {
	if c.conn == nil {
		return nil
	}
	return c.conn.SetReadDeadline(t)
}

// SetWriteDeadline sets the deadline for future writes.
// Returns nil on engine-integrated connections where deadlines are not supported.
func (c *Conn) SetWriteDeadline(t time.Time) error {
	if c.conn == nil {
		return nil
	}
	return c.conn.SetWriteDeadline(t)
}

// SetPingHandler sets the handler for ping frames. The default handler
// replies with a pong containing the same payload.
func (c *Conn) SetPingHandler(h func(data []byte) error) { c.pingHandler = h }

// SetPongHandler sets the handler for pong frames. The default is a no-op.
func (c *Conn) SetPongHandler(h func(data []byte) error) { c.pongHandler = h }

// SetCloseHandler sets the handler for close frames. The default handler
// echoes the close frame back and returns a [CloseError].
func (c *Conn) SetCloseHandler(h func(code int, text string) error) { c.closeHandler = h }

// PingHandler returns the current ping handler.
func (c *Conn) PingHandler() func(data []byte) error { return c.pingHandler }

// PongHandler returns the current pong handler.
func (c *Conn) PongHandler() func(data []byte) error { return c.pongHandler }

// CloseHandler returns the current close handler.
func (c *Conn) CloseHandler() func(code int, text string) error { return c.closeHandler }

// EnableWriteCompression enables or disables write compression for this
// connection. Compression must have been negotiated during the upgrade
// handshake; this only controls whether subsequent writes actually compress.
func (c *Conn) EnableWriteCompression(enable bool) {
	c.compressDisabled = !enable
}

// SetCompressionLevel sets the flate compression level for subsequent writes.
// Valid range: -2 (HuffmanOnly) to 9 (BestCompression), or -1 (DefaultCompression).
func (c *Conn) SetCompressionLevel(level int) error {
	if level < minCompressionLevel || level > maxCompressionLevel {
		return errors.New("websocket: invalid compression level")
	}
	c.compressLevel = level
	return nil
}

// CloseError is returned when a close frame is received.
type CloseError struct {
	Code int
	Text string
}

func (e *CloseError) Error() string {
	s := "websocket: close " + strconv.Itoa(e.Code)
	if e.Text != "" {
		s += ": " + e.Text
	}
	return s
}

// IsCloseError returns true if err is a CloseError with one of the given codes.
func IsCloseError(err error, codes ...int) bool {
	var ce *CloseError
	if !errors.As(err, &ce) {
		return false
	}
	for _, c := range codes {
		if ce.Code == c {
			return true
		}
	}
	return false
}

// IsUnexpectedCloseError returns true if err is a CloseError whose code
// is NOT in the given list.
func IsUnexpectedCloseError(err error, expectedCodes ...int) bool {
	var ce *CloseError
	if !errors.As(err, &ce) {
		return false
	}
	for _, c := range expectedCodes {
		if ce.Code == c {
			return false
		}
	}
	return true
}

// FormatCloseMessage creates a close frame payload with the given code and text.
func FormatCloseMessage(code int, text string) []byte {
	buf := make([]byte, 2+len(text))
	binary.BigEndian.PutUint16(buf, uint16(code))
	copy(buf[2:], text)
	return buf
}
