//go:build linux

package websocket

import (
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// A detached conn whose peer stops reading is refused at the engine's unsent
// limit (64 MiB): the write that finds the backlog over it is dropped and the
// conn is closed through the engine's detach queue. The write hook has no
// error return, so before the engine reported the refusal through OnError a
// handler that wrote faster than the engine's loop closed the conn got nil
// from every write after it (a refused write costs a few instructions, so a
// loop of them finishes before the loop thread runs), and learned of the cut
// only when it next wrote after the close, if the close came before the loop
// of writes was done.

const (
	refusedChunk = 1 << 20
	refusedMax   = 400 // writes the handler may make; the limit is 64
	// The conn takes refusedChunk-sized writes until 64 MiB are unsent: the
	// kernel's send buffer and the peer's receive buffer hold a few MiB more.
	refusedBound = 64 + 16
)

func refusedEngines(t *testing.T) []celeris.EngineType {
	t.Helper()
	return append(engineKinds(t), celeris.Adaptive)
}

// refusedOutcome is what one handler saw of a refusal.
type refusedOutcome struct {
	nilWrites int
	first     error // the first write that failed
	second    error // the write right after it

	closedSeen bool // the engine finished the close within the wait
	afterClose error
	ping       error
	control    error
	nextWriter error
	prepared   error
	read       error // what the reading goroutine's ReadMessage returned
	readSeen   bool
	close1     error
	close2     error
}

func TestWriteAfterRefusalReturnsEngineError(t *testing.T) {
	for _, kind := range refusedEngines(t) {
		t.Run(kind.String(), func(t *testing.T) {
			res := make(chan refusedOutcome, 1)
			chunk := make([]byte, refusedChunk)
			pm, err := NewPreparedMessage(BinaryMessage, []byte("p"))
			if err != nil {
				t.Fatal(err)
			}
			addr, shutdown, _ := startNativeServerCfg(t, celeris.Config{Engine: kind}, Config{
				CheckOrigin: func(*celeris.Context) bool { return true },
				Handler: func(c *Conn) {
					var o refusedOutcome
					readErr := make(chan error, 1)
					go func() { // the read side, as an echo handler has
						for {
							if _, _, err := c.ReadMessage(); err != nil {
								readErr <- err
								return
							}
						}
					}()
					for o.nilWrites < refusedMax {
						if o.first = c.WriteMessage(BinaryMessage, chunk); o.first != nil {
							break
						}
						o.nilWrites++
					}
					o.second = c.WriteMessage(BinaryMessage, chunk[:1])
					select {
					case <-c.Context().Done():
						o.closedSeen = true
					case <-time.After(10 * time.Second):
					}
					o.afterClose = c.WriteMessage(BinaryMessage, chunk[:1])
					o.ping = c.WritePing(nil)
					o.control = c.WriteControl(int(OpPong), nil, time.Now().Add(time.Second))
					_, o.nextWriter = c.NextWriter(BinaryMessage)
					o.prepared = c.WritePreparedMessage(pm)
					select {
					case o.read = <-readErr:
						o.readSeen = true
					case <-time.After(10 * time.Second):
					}
					o.close1 = c.Close()
					o.close2 = c.Close()
					res <- o
				},
			})
			client := dialSmallRcvBuf888(t, addr) // reads nothing
			// Pings, as a peer that is alive but reads nothing sends: the
			// handler's reader answers each with a pong.
			stop := make(chan struct{})
			go func() {
				for {
					select {
					case <-stop:
						return
					case <-time.After(2 * time.Millisecond):
						_ = client.writeClientFrame(true, OpPing, []byte("p"))
					}
				}
			}()
			// The peer goes before the server stops, which would otherwise wait
			// for it to take the 64 MiB it was sent.
			defer func() { close(stop); _ = client.conn.Close(); shutdown() }()

			select {
			case o := <-res:
				t.Logf("%s: %d writes returned nil, then %v", kind, o.nilWrites, o.first)
				if o.first == nil {
					t.Fatalf("all %d writes returned nil: the refusal at the engine's unsent limit was not reported", o.nilWrites)
				}
				if o.nilWrites > refusedBound {
					t.Errorf("%d writes of %d bytes returned nil before the error, want at most %d", o.nilWrites, refusedChunk, refusedBound)
				}
				// The first write after the refusal, a later one, and the same
				// writes after the engine finished the close: one error, which
				// is the engine's (ErrStreamRefused) and, as on any closed
				// conn, ErrWriteClosed.
				for name, err := range map[string]error{
					"first write":           o.first,
					"second write":          o.second,
					"write after the close": o.afterClose,
					"WritePing":             o.ping,
					"WriteControl":          o.control,
					"NextWriter":            o.nextWriter,
					"WritePreparedMessage":  o.prepared,
				} {
					if !errors.Is(err, celeris.ErrStreamRefused) {
						t.Errorf("%s returned %v, want an error that wraps celeris.ErrStreamRefused", name, err)
					}
					if !errors.Is(err, ErrWriteClosed) {
						t.Errorf("%s returned %v, want an error that wraps ErrWriteClosed", name, err)
					}
				}
				if !o.closedSeen {
					t.Error("the engine did not close the refused connection within 10 s")
				}
				if !o.readSeen {
					t.Error("ReadMessage did not return after the refusal")
				} else if !errors.Is(o.read, celeris.ErrStreamRefused) || !errors.Is(o.read, ErrWriteClosed) {
					t.Errorf("ReadMessage returned %v after the refusal, want the error the writes return", o.read)
				}
				if o.close1 != nil || o.close2 != nil {
					t.Errorf("Close returned %v, then %v", o.close1, o.close2)
				}
			case <-time.After(60 * time.Second):
				t.Fatal("handler never returned")
			}
		})
	}
}

// A peer that reads slowly but stays under the limit is never refused: no
// write returns an error, and what was written reaches the peer in full.
func TestSlowPeerUnderLimitIsNotRefused(t *testing.T) {
	const msgs = 24 // MiB, a third of the limit
	for _, kind := range refusedEngines(t) {
		t.Run(kind.String(), func(t *testing.T) {
			res := make(chan error, 1)
			wrote := make(chan struct{})
			chunk := make([]byte, refusedChunk)
			addr, shutdown, _ := startNativeServerCfg(t, celeris.Config{Engine: kind}, Config{
				CheckOrigin: func(*celeris.Context) bool { return true },
				Handler: func(c *Conn) {
					var err error
					for i := 0; i < msgs && err == nil; i++ {
						err = c.WriteMessage(BinaryMessage, chunk)
					}
					close(wrote)
					// Linger: the handler returning would close the conn.
					<-c.Context().Done()
					res <- err
				},
			})
			client := dialSmallRcvBuf888(t, addr)
			defer func() { _ = client.conn.Close(); shutdown() }()

			select {
			case <-wrote:
			case <-time.After(30 * time.Second):
				t.Fatal("the handler's writes did not finish")
			}
			// The peer starts reading only now: everything is queued.
			total := msgs * (refusedChunk + 10) // 2 header bytes + 8 length bytes
			_ = client.conn.SetReadDeadline(time.Now().Add(30 * time.Second))
			if n, err := io.CopyN(io.Discard, client.br, int64(total)); err != nil {
				t.Fatalf("the peer read %d of %d bytes: %v", n, total, err)
			}
			_ = client.conn.Close()
			select {
			case err := <-res:
				if err != nil {
					t.Errorf("a write returned %v on a connection that was never refused", err)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("handler never returned")
			}
		})
	}
}

// A later error does not replace the refusal: a peer that resets (or half-
// closes) while the engine is closing the refused conn leaves the writes with
// the error of the refusal.
func TestRefusalErrorSurvivesPeerClose(t *testing.T) {
	for _, kind := range refusedEngines(t) {
		for _, how := range []string{"reset", "fin"} {
			t.Run(kind.String()+"/"+how, func(t *testing.T) {
				type outcome struct{ first, later, ping, read error }
				res := make(chan outcome, 1)
				refused := make(chan struct{})
				proceed := make(chan struct{})
				chunk := make([]byte, refusedChunk)
				addr, shutdown, _ := startNativeServerCfg(t, celeris.Config{Engine: kind}, Config{
					CheckOrigin: func(*celeris.Context) bool { return true },
					Handler: func(c *Conn) {
						var o outcome
						readErr := make(chan error, 1)
						go func() {
							for {
								if _, _, err := c.ReadMessage(); err != nil {
									readErr <- err
									return
								}
							}
						}()
						for i := 0; i < refusedMax && o.first == nil; i++ {
							o.first = c.WriteMessage(BinaryMessage, chunk)
						}
						close(refused)
						<-proceed
						time.Sleep(300 * time.Millisecond) // the engine sees the peer's close
						o.later = c.WriteMessage(BinaryMessage, chunk[:1])
						o.ping = c.WritePing(nil)
						select {
						case o.read = <-readErr:
						case <-time.After(10 * time.Second):
						}
						res <- o
					},
				})
				client := dialSmallRcvBuf888(t, addr)
				defer func() { _ = client.conn.Close(); shutdown() }()
				select {
				case <-refused:
				case <-time.After(30 * time.Second):
					t.Fatal("handler never saw the refusal")
				}
				tcp := client.conn.(*net.TCPConn)
				if how == "reset" {
					_ = tcp.SetLinger(0)
					_ = tcp.Close()
				} else {
					_ = tcp.CloseWrite()
				}
				close(proceed)
				select {
				case o := <-res:
					for name, err := range map[string]error{"first write": o.first, "write after the peer closed": o.later, "WritePing": o.ping, "ReadMessage": o.read} {
						if !errors.Is(err, celeris.ErrStreamRefused) {
							t.Errorf("%s returned %v, want an error that wraps celeris.ErrStreamRefused", name, err)
						}
					}
				case <-time.After(60 * time.Second):
					t.Fatal("handler never returned")
				}
			})
		}
	}
}
