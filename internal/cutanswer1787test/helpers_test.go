package cutanswer1787test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/internal/nativetest"
)

type cell struct {
	name   string
	engine celeris.EngineType
}

// modes are the two ways a route is dispatched: on the event loop (on HTTP/2
// its inline writer), and Async (a goroutine; on HTTP/2 the queued writer).
var modes = []string{"inline", "async"}

var protocols = []string{"h1", "h2c"}

// startServer starts a server of the cell's engine and registers every handler
// twice, under /inline/<name> and /async/<name>.
func startServer(t *testing.T, c cell, register func(add func(name string, h celeris.HandlerFunc), s *celeris.Server)) string {
	t.Helper()
	r := nativetest.StartAddr(t, func(addr string) *celeris.Server {
		s := celeris.New(celeris.Config{
			Engine:          c.engine,
			Addr:            addr,
			WriteTimeout:    10 * time.Second,
			ShutdownTimeout: 2 * time.Second,
			Logger:          slog.New(slog.DiscardHandler),
		})
		register(func(name string, h celeris.HandlerFunc) {
			s.Any("/inline/"+name, h)
			for _, route := range s.Any("/async/"+name, h) {
				route.Async()
			}
		}, s)
		return s
	}, nativetest.Options[*celeris.Server]{})
	if info := r.Server.EngineInfo(); info == nil || info.Type != c.engine {
		t.Fatalf("the server for %s runs %+v", c.name, info)
	}
	return r.Addr
}

// answer is what one request's client saw. err is nil only for a whole
// response: the head and the body's own end.
type answer struct {
	resp *http.Response // nil when not even the head arrived
	body string
	err  error
}

// fetch sends one request on a connection of its own (so that net/http's client
// never retries it) over HTTP/1.1 or HTTP/2 cleartext. A response that does not
// end within 10 s fails the test: a client left waiting is not a cut one.
func fetch(t *testing.T, proto, method, url string) answer {
	t.Helper()
	var p http.Protocols
	if proto == "h2c" {
		p.SetUnencryptedHTTP2(true)
	} else {
		p.SetHTTP1(true)
	}
	tr := &http.Transport{Protocols: &p, DisableCompression: true}
	defer tr.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.RoundTrip(req)
	var a answer
	if err != nil {
		a.err = err
	} else {
		defer func() { _ = resp.Body.Close() }()
		b, rerr := io.ReadAll(resp.Body)
		a = answer{resp: resp, body: string(b), err: rerr}
		if want := map[string]int{"h1": 1, "h2c": 2}[proto]; resp.ProtoMajor != want {
			t.Fatalf("%s: answered over HTTP/%d", proto, resp.ProtoMajor)
		}
	}
	var ne net.Error
	if ctx.Err() != nil || errors.As(a.err, &ne) && ne.Timeout() {
		t.Fatalf("%s %s %s: no end of the response within 10 s (err %v)", proto, method, url, a.err)
	}
	return a
}
