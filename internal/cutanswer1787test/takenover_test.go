package cutanswer1787test

// A request that something took over (a WebSocket, an SSE stream, the raw write
// function) is not written under when a handler around it then fails
// (celeris#852): the failure answer is only for a request nothing was sent on.

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
	"github.com/goceleris/celeris/middleware/websocket"
)

var takenFailures = []string{"error", "panic"}

// failAfter runs the rest of the chain, which takes the request over, and then
// fails.
func failAfter(kind string) celeris.HandlerFunc {
	return func(c *celeris.Context) error {
		if err := c.Next(); err != nil {
			return err
		}
		if kind == "panic" {
			panic("after the request was taken over")
		}
		return celeris.NewHTTPError(429, "Too Many Requests")
	}
}

// rawExchange sends req and returns what the server sent until it closed, or
// for two seconds.
func rawExchange(t *testing.T, addr, req string) string {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.WriteString(conn, req); err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(bufio.NewReader(conn))
	return string(b)
}

func TestTakenOverRequestNotWrittenUnder(t *testing.T) {
	for _, cl := range cells(t) {
		t.Run(cl.name, func(t *testing.T) {
			addr := startServer(t, cl, func(_ func(string, celeris.HandlerFunc), s *celeris.Server) {
				ws := websocket.New(websocket.Config{Handler: func(c *websocket.Conn) {
					// After the handler around has failed (native engines).
					time.Sleep(100 * time.Millisecond)
					_ = c.WriteMessage(websocket.TextMessage, []byte("hello-frame"))
				}})
				events := sse.New(sse.Config{Handler: func(c *sse.Client) {
					time.Sleep(100 * time.Millisecond)
					_ = c.Send(sse.Event{Data: "hello-event"})
				}})
				for _, kind := range takenFailures {
					s.GET("/inline/ws/"+kind, failAfter(kind), ws)
					s.GET("/async/ws/"+kind, failAfter(kind), ws).Async()
					s.GET("/inline/sse/"+kind, failAfter(kind), events)
					s.GET("/async/sse/"+kind, failAfter(kind), events).Async()
					raw := func(c *celeris.Context) error {
						done := c.Detach()
						write := c.WSRawWriteFn()
						if write == nil {
							done()
							return c.Next()
						}
						go func() {
							defer done()
							time.Sleep(100 * time.Millisecond)
							write([]byte("HTTP/1.1 200 OK\r\ncontent-length: 9\r\nconnection: close\r\n\r\nraw-bytes"))
						}()
						return nil
					}
					s.GET("/inline/raw/"+kind, failAfter(kind), raw)
					s.GET("/async/raw/"+kind, failAfter(kind), raw).Async()
				}
			})
			for _, mode := range modes {
				for _, kind := range takenFailures {
					t.Run(mode+"/websocket/"+kind, func(t *testing.T) {
						got := rawExchange(t, addr, "GET /"+mode+"/ws/"+kind+" HTTP/1.1\r\nHost: x\r\n"+
							"Upgrade: websocket\r\nConnection: Upgrade\r\n"+
							"Sec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n\r\n")
						if !strings.HasPrefix(got, "HTTP/1.1 101 ") || !strings.Contains(got, "hello-frame") ||
							strings.Count(got, "HTTP/1.1") != 1 {
							t.Errorf("want a 101 and the frame, and no second response: %q", got)
						}
					})
					for _, proto := range protocols {
						// middleware/sse refuses an HTTP/2 stream on an event
						// loop thread by design: no stream to leave alone there.
						// Not a skip, which the unit job counts.
						if mode == "inline" && proto == "h2c" && cl.engine != celeris.Std {
							continue
						}
						t.Run(mode+"/sse/"+proto+"/"+kind, func(t *testing.T) {
							a := fetch(t, proto, "GET", "http://"+addr+"/"+mode+"/sse/"+kind)
							if a.resp == nil || a.resp.StatusCode != http.StatusOK ||
								!strings.Contains(a.body, "data: hello-event") ||
								strings.Contains(a.body, "Too Many") || strings.Contains(a.body, "Internal Server") {
								t.Errorf("want the event stream alone, got %+v body %q err %v", a.resp, a.body, a.err)
							}
						})
					}
					if cl.engine == celeris.Std {
						continue // no raw write function
					}
					t.Run(mode+"/raw/"+kind, func(t *testing.T) {
						got := rawExchange(t, addr, "GET /"+mode+"/raw/"+kind+" HTTP/1.1\r\nHost: x\r\n\r\n")
						if !strings.HasSuffix(got, "\r\n\r\nraw-bytes") || strings.Count(got, "HTTP/1.1") != 1 {
							t.Errorf("want the raw response alone: %q", got)
						}
					})
				}
			}
		})
	}
}
