package engine

// The event loops' WebSocket yield.
//
// An epoll loop or an io_uring worker that handed WebSocket data to a reader
// during a batch of events calls runtime.Gosched once, on its own thread, just
// before it waits for the next batch (epoll.Loop.yieldAfterWSBatch,
// iouring.Worker.yieldAfterWSBatch). The loop goroutine is locked to its
// thread, so the call stops the thread and hands its processor, with the woken
// reader in the run-next slot, to another thread at once, instead of leaving
// the reader behind a thread that is about to sleep in the kernel. The loop
// resumes when a processor takes it from the global run queue.
//
// What counts as a batch that delivered is decided where the data is handed
// over: the engine wraps the connection's WSDataDelivery callback when the
// connection detaches (OnDetach), so a read that is not delivered to a
// WebSocket reader, every HTTP request among them, runs the engine's read path
// unchanged. The wrapper runs on the thread that delivers. With
// AsyncHandlers, a connection whose handler was promoted to its dispatch
// goroutine is fed by that goroutine, not by the loop, and the wrapper does
// nothing for it: the yield is made by the loop, after a batch in which the
// loop itself delivered a frame, and never for a frame a dispatch goroutine
// delivered. A route that is not marked async is served inline even when
// AsyncHandlers is set, as is its upgrade, so that connection yields.
//
// Which deliveries ask for the yield is decided by the frames, not by the size
// of the read: WSFrameTracker follows the client's frame headers in the bytes
// handed over and asks only when a delivery completes a small message, one
// whose frames fit in one read buffer. A delivery that completes no message
// wakes a reader that cannot finish a read, and a large message is left to
// arrive without yields, as the engines did before the yield existed.

// wsMaxHeader is the longest client frame header: 2 bytes, an 8-byte extended
// length and the 4-byte masking key.
const wsMaxHeader = 14

// WSFrameTracker is a connection's view of the frames its client sends,
// enough to tell which deliveries complete a small message. It reads only the
// frame headers (RFC 6455 section 5.2) and skips the payload by its length, so
// a delivery inside a frame costs a compare and a subtract. The engine hands
// the connection's bytes to the reader in order and from the first frame on
// (the bytes after the upgrade request are delivered through the same wrapped
// callback, or not at all), so the tracker starts on a frame boundary.
//
// A message is small when all its frames together, headers included, are at
// most bufSize bytes on the wire: such a message can arrive in one read, and
// the delivery that completes it asks for the yield. A control frame (ping,
// pong, close) is a small message of its own and may come between the
// fragments of a data message. A larger message never asks, so its reads run
// as they did before the yield existed, whatever sizes the kernel cuts them to.
//
// A delivery asks when it holds the last byte of at least one small message:
// several small messages in one delivery ask once, and a delivery that also
// starts the next frame still asks.
//
// Bytes that do not parse as client frames (an unmasked frame, a reserved
// opcode or bit, a length with its top bit set, a control frame that is
// fragmented or longer than 125 bytes, a continuation with no message to
// continue) switch the tracker off for good: it never asks again. The
// middleware closes such a connection anyway; the tracker only must not guess.
//
// The zero value is a connection before its first frame. One goroutine at a
// time: the loop thread, or the dispatch goroutine of a promoted connection.
type WSFrameTracker struct {
	owed    uint64 // payload bytes of the current frame not yet seen (inFrame)
	msgWire uint64 // wire bytes of the data message so far, capped at bufSize+1
	hdr     [wsMaxHeader]byte
	hdrN    uint8 // bytes of a header split across deliveries, held in hdr
	inFrame bool  // a header was read and its payload is owed
	fin     bool  // the current frame ends its message
	ctrl    bool  // the current frame is a control frame
	inMsg   bool  // a fragmented data message is open (a FIN 0 frame was seen)
	off     bool  // the bytes did not parse: never ask again
}

// Off switches the tracker off for good: a connection whose bytes it can no
// longer see in full (a promoted connection) must not ask for a yield later.
func (t *WSFrameTracker) Off() { t.off = true }

// IsOff reports whether the tracker was switched off.
func (t *WSFrameTracker) IsOff() bool { return t.off }

// Note records one delivery of the connection's bytes, read into a buffer of
// bufSize bytes, and reports whether the loop should yield after the batch it
// is in: true when the delivery completed at least one small message.
func (t *WSFrameTracker) Note(data []byte, bufSize int) bool {
	yield := false
	for len(data) > 0 && !t.off {
		if t.inFrame {
			if uint64(len(data)) < t.owed {
				t.owed -= uint64(len(data))
				return yield
			}
			data = data[t.owed:]
			t.owed = 0
			t.inFrame = false
			if t.endFrame(bufSize) {
				yield = true
			}
			continue
		}
		// A header. The common case reads it in place; a header split across
		// deliveries is gathered in t.hdr first.
		if t.hdrN == 0 && len(data) >= 2 {
			if data[1]&0x80 == 0 { // a client frame is masked
				t.off = true
				return yield
			}
			if n := wsHeaderLen(data[1]); len(data) >= n {
				if !t.startFrame(data[:n], bufSize) {
					return yield
				}
				data = data[n:]
				if !t.inFrame && t.endFrame(bufSize) { // an empty payload
					yield = true
				}
				continue
			}
		}
		need := 2
		if t.hdrN >= 2 {
			need = wsHeaderLen(t.hdr[1])
		}
		c := copy(t.hdr[t.hdrN:need], data)
		t.hdrN += uint8(c)
		data = data[c:]
		if int(t.hdrN) < need {
			continue // the delivery ended inside the header
		}
		if need == 2 {
			if t.hdr[1]&0x80 == 0 { // a client frame is masked
				t.off = true
				return yield
			}
			continue // the length byte is in: it decides the rest of the header
		}
		t.hdrN = 0
		if !t.startFrame(t.hdr[:need], bufSize) {
			return yield
		}
		if !t.inFrame && t.endFrame(bufSize) {
			yield = true
		}
	}
	return yield
}

// wsHeaderLen is the length of a client frame header from its second byte.
func wsHeaderLen(b1 byte) int {
	switch b1 & 0x7f {
	case 126:
		return 2 + 2 + 4
	case 127:
		return 2 + 8 + 4
	}
	return 2 + 4
}

// startFrame reads a complete header h and opens its frame; false (and the
// tracker off) when h is not a valid client frame header.
func (t *WSFrameTracker) startFrame(h []byte, bufSize int) bool {
	b0, b1 := h[0], h[1]
	op := b0 & 0x0f
	if b0&0x30 != 0 || b1&0x80 == 0 { // RSV2, RSV3, or not masked
		t.off = true
		return false
	}
	var n uint64
	switch b1 & 0x7f {
	case 126:
		n = uint64(h[2])<<8 | uint64(h[3])
	case 127:
		n = uint64(h[2])<<56 | uint64(h[3])<<48 | uint64(h[4])<<40 | uint64(h[5])<<32 |
			uint64(h[6])<<24 | uint64(h[7])<<16 | uint64(h[8])<<8 | uint64(h[9])
		if n>>63 != 0 {
			t.off = true
			return false
		}
	default:
		n = uint64(b1 & 0x7f)
	}
	fin := b0&0x80 != 0
	switch {
	case op >= 8: // close, ping, pong; 11 to 15 are reserved
		if op > 10 || !fin || n > 125 {
			t.off = true
			return false
		}
		t.ctrl = true
	case op == 0: // continuation
		if !t.inMsg {
			t.off = true
			return false
		}
		t.ctrl = false
	case op <= 2: // text, binary: a new message
		if t.inMsg {
			t.off = true
			return false
		}
		t.ctrl = false
		t.msgWire = 0
	default: // 3 to 7 are reserved
		t.off = true
		return false
	}
	if !t.ctrl {
		limit := uint64(bufSize) + 1
		if w := uint64(len(h)) + n; t.msgWire+w > limit || w > limit {
			t.msgWire = limit
		} else {
			t.msgWire += w
		}
		t.inMsg = !fin
	}
	t.fin = fin
	t.owed = n
	t.inFrame = n > 0
	return true
}

// endFrame closes the current frame and reports whether it completed a small
// message.
func (t *WSFrameTracker) endFrame(bufSize int) bool {
	if t.ctrl {
		return true
	}
	if !t.fin {
		return false
	}
	small := t.msgWire <= uint64(bufSize)
	t.msgWire = 0
	return small
}
