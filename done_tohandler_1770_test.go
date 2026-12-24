package celeris

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// celeris#1770: a detached response ends when done was called and the handler
// returned. Under ToHandler too: a writer call made after both answers
// ErrStreamEnded and sends nothing, as on the std engine.
//
// The goroutine calls done only once ToHandler has marked the return (bounded:
// if it never marks it, done is called anyway and the writes show what that
// does), and writes at once, while ServeHTTP may still be waking up.
func TestToHandlerDoneAfterTheReturnRefusesWriters1770(t *testing.T) {
	type result struct{ header, write, flush error }
	for _, proto := range []string{"h1", "h2c"} {
		for _, writer := range []string{"used", "unused"} {
			t.Run(proto+"/"+writer, func(t *testing.T) {
				results := make(chan result, 1)
				url, client := serveToHandler1770(t, proto, func(c *Context) error {
					done := c.Detach()
					snap := c.detachSnap
					sw := c.StreamWriter()
					if writer == "used" {
						if _, err := sw.Write([]byte("early;")); err != nil {
							return err
						}
					}
					go func() {
						for end := time.Now().Add(2 * time.Second); !snap.returned.Load() && time.Now().Before(end); {
							time.Sleep(100 * time.Microsecond)
						}
						done()
						var r result
						r.header = sw.WriteHeader(201, nil)
						_, r.write = sw.Write([]byte("LATE"))
						r.flush = sw.Flush()
						results <- r
					}()
					return nil
				})
				want := ""
				if writer == "used" {
					want = "early;"
				}
				for i := range 10 {
					// The response is judged after the calls: a write that was
					// not refused can also be cut by ServeHTTP's return, and
					// then the client's error is the lesser news.
					status, body, err := get1770(client, url)
					r := <-results
					for call, err := range map[string]error{"WriteHeader": r.header, "Write": r.write, "Flush": r.flush} {
						if !errors.Is(err, ErrStreamEnded) {
							t.Errorf("request %d: %s after done, the handler returned: %v; want ErrStreamEnded", i, call, err)
						}
					}
					if err != nil || status != http.StatusOK || body != want {
						t.Errorf("request %d: got %d %q, %v; want 200 %q", i, status, body, err, want)
					}
					if t.Failed() {
						return
					}
				}
			})
		}
	}
}

// The other order keeps its answer: what the handler itself writes after its
// own done, before it returns, is sent.
func TestToHandlerWritesAfterDoneBeforeTheReturnAreSent1770(t *testing.T) {
	for _, proto := range []string{"h1", "h2c"} {
		t.Run(proto, func(t *testing.T) {
			results := make(chan error, 1)
			url, client := serveToHandler1770(t, proto, func(c *Context) error {
				done := c.Detach()
				sw := c.StreamWriter()
				done()
				_, err := sw.Write([]byte("own;"))
				results <- errors.Join(err, sw.Flush())
				return nil
			})
			status, body, getErr := get1770(client, url)
			if err := <-results; err != nil {
				t.Errorf("the handler's write after its own done: %v", err)
			}
			if getErr != nil || status != http.StatusOK || body != "own;" {
				t.Errorf("got %d %q, %v; want 200 \"own;\"", status, body, getErr)
			}
		})
	}
}

func serveToHandler1770(t *testing.T, proto string, h HandlerFunc) (string, *http.Client) {
	t.Helper()
	var protocols http.Protocols
	if proto == "h2c" {
		protocols.SetUnencryptedHTTP2(true)
	} else {
		protocols.SetHTTP1(true)
	}
	srv := httptest.NewUnstartedServer(ToHandler(h))
	srv.Config.Protocols = &protocols
	srv.Start()
	t.Cleanup(srv.Close)
	tr := &http.Transport{Protocols: &protocols}
	t.Cleanup(tr.CloseIdleConnections)
	return srv.URL, &http.Client{Transport: tr, Timeout: 10 * time.Second}
}

func get1770(client *http.Client, url string) (int, string, error) {
	resp, err := client.Get(url)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), err
}
