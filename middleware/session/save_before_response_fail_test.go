package session

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// When the store write that has to come before the response fails, the cookie
// is not sent and the error handler answers: on every engine and protocol, for
// a handler that returns the error its response method gave and for one that
// drops it.
func TestSessionSaveFailureAnswersThroughErrorHandler(t *testing.T) {
	filePath := filepath.Join(t.TempDir(), "f.bin")
	if err := os.WriteFile(filePath, make([]byte, 256<<10), 0o600); err != nil {
		t.Fatal(err)
	}
	kinds := []string{respString, respBlobLarge, respNoContent, respRedirect, respStream, respFile, "dropped"}
	engines := matrixEngines()
	if testing.Short() {
		kinds = []string{respString, respStream, "dropped"}
		engines = engines[:1]
	}
	for _, e := range engines {
		for _, h2 := range []bool{false, true} {
			if testing.Short() && h2 {
				continue
			}
			proto := "h1"
			if h2 {
				proto = "h2"
			}
			t.Run(fmt.Sprintf("%s/%s", engineName(e), proto), func(t *testing.T) {
				st := newLeakStore(10 * time.Millisecond)
				st.fail.Store(true)
				cfg := celeris.Config{Engine: e, Workers: 2, Protocol: celeris.HTTP1}
				if h2 {
					cfg.Protocol = celeris.H2C
				}
				base := startServerWith(t, cfg, func(s *celeris.Server) {
					s.Use(New(Config{Store: st, ErrorHandler: func(c *celeris.Context, err error) error {
						return c.String(503, "answered: %v", err)
					}}))
					for _, k := range kinds {
						if k == "dropped" {
							s.GET("/w/"+k, func(c *celeris.Context) error {
								FromContext(c).Set("seen", ".")
								_ = c.String(200, "ok")
								return nil
							})
							continue
						}
						s.GET("/w/"+k, matrixHandler(k, h2 || e == celeris.Std, filePath))
					}
				})
				client := matrixClient(t, h2)
				for _, k := range kinds {
					t.Run(k, func(t *testing.T) {
						resp, err := client.Get(base + "/w/" + k)
						if err != nil {
							t.Fatalf("GET: %v", err)
						}
						body, _ := io.ReadAll(resp.Body)
						_ = resp.Body.Close()
						if resp.StatusCode != 503 || !strings.HasPrefix(string(body), "answered: store down") {
							t.Errorf("got %d %q, want the error handler's 503", resp.StatusCode, body)
						}
						if sc := resp.Header.Values("Set-Cookie"); len(sc) != 0 {
							t.Errorf("Set-Cookie %q on a response whose session was not saved", sc)
						}
					})
				}
			})
		}
	}
}

// Without an ErrorHandler the error goes up the chain and the router answers
// 500, with no session cookie.
func TestSessionSaveFailureDefaultAnswer(t *testing.T) {
	st := newLeakStore(time.Millisecond)
	st.fail.Store(true)
	base := startServerWith(t, celeris.Config{Engine: celeris.Std, Protocol: celeris.HTTP1}, func(s *celeris.Server) {
		s.Use(New(Config{Store: st}))
		s.GET("/w", matrixHandler(respString, true, ""))
	})
	resp, err := http.Get(base + "/w")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 500 {
		t.Errorf("status %d, want 500", resp.StatusCode)
	}
	if sc := resp.Header.Values("Set-Cookie"); len(sc) != 0 {
		t.Errorf("Set-Cookie %q", sc)
	}
}

// What a handler changes after its response has left is saved after the chain,
// as before: the response carries the session as it was when it left, and the
// store holds the later change shortly after.
func TestSessionChangeAfterResponseSavedAfterChain(t *testing.T) {
	engines := matrixEngines()
	if testing.Short() {
		engines = engines[:1]
	}
	for _, e := range engines {
		t.Run(engineName(e), func(t *testing.T) {
			st := newLeakStore(100 * time.Millisecond)
			base := startServerWith(t, celeris.Config{Engine: e, Workers: 2, Protocol: celeris.HTTP1}, func(s *celeris.Server) {
				s.Use(New(Config{Store: st}))
				s.GET("/w", func(c *celeris.Context) error {
					se := FromContext(c)
					se.Set("a", "1")
					err := c.String(200, "ok")
					se.Set("b", "2")
					return err
				})
				s.GET("/peek", func(c *celeris.Context) error {
					se := FromContext(c)
					return c.String(200, "%s%s", se.GetString("a"), se.GetString("b"))
				})
			})
			client := matrixClient(t, false)
			resp, err := client.Get(base + "/w")
			if err != nil {
				t.Fatal(err)
			}
			id := sessionCookieID(resp)
			stored := st.has(id)
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if id == "" || !stored {
				t.Fatalf("the response left before the session was saved (cookie %q)", id)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				req, _ := http.NewRequest("GET", base+"/peek", nil)
				req.AddCookie(&http.Cookie{Name: "celeris_session", Value: id})
				resp2, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(resp2.Body)
				_ = resp2.Body.Close()
				if string(body) == "12" {
					return
				}
				if time.Now().After(deadline) {
					t.Fatalf("the change made after the response never reached the store: %q", body)
				}
				time.Sleep(50 * time.Millisecond)
			}
		})
	}
}

// On HTTP/2 a detached goroutine that uses a StreamWriter for the first time
// after its handler returned is refused, and the refusal never reaches the session the
// handler changed, which another request may be using by then (celeris#904).
// Run with -race.
func TestSessionLateStreamWriterAfterHandlerH2(t *testing.T) {
	if testing.Short() {
		t.Skip("native engine test skipped in -short")
	}
	for _, e := range matrixEngines() {
		if e == celeris.Std {
			continue
		}
		t.Run(engineName(e), func(t *testing.T) {
			st := newLeakStore(time.Millisecond)
			errs := make(chan error, 64)
			base := startServerWith(t, celeris.Config{Engine: e, Workers: 2, Protocol: celeris.H2C}, func(s *celeris.Server) {
				s.Use(New(Config{Store: st}))
				// Tells the goroutine when the handler chain has returned, so
				// its first call is late whatever the machine's load.
				s.Use(func(c *celeris.Context) error {
					returned := make(chan struct{})
					c.Set("returned", returned)
					err := c.Next()
					close(returned)
					return err
				})
				s.GET("/late", func(c *celeris.Context) error {
					FromContext(c).Set("seen", ".")
					sw := c.StreamWriter()
					if sw == nil {
						return c.String(500, "no stream writer")
					}
					// The valid shape (celeris#904): detach, so the Context
					// is the goroutine's until it is done, and let the
					// goroutine's first call come after the handler returned.
					done := c.Detach()
					v, _ := c.Get("returned")
					returned := v.(chan struct{})
					go func() {
						defer done()
						<-returned
						time.Sleep(20 * time.Millisecond)
						errs <- sw.WriteHeader(200, nil)
					}()
					return nil
				})
				s.GET("/other", func(c *celeris.Context) error {
					se := FromContext(c)
					se.Set("n", se.GetString("n")+"x")
					return c.String(200, "ok")
				})
			})
			client := matrixClient(t, true)
			const n = 20
			for i := 0; i < n; i++ {
				resp, err := client.Get(base + "/late")
				if err != nil {
					t.Fatal(err)
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				_ = resp.Body.Close()
				// Requests that take pooled sessions while the late call is pending.
				for j := 0; j < 5; j++ {
					r2, err := client.Get(base + "/other")
					if err != nil {
						t.Fatal(err)
					}
					_, _ = io.Copy(io.Discard, r2.Body)
					_ = r2.Body.Close()
				}
			}
			for i := 0; i < n; i++ {
				select {
				case err := <-errs:
					if err == nil {
						t.Errorf("late WriteHeader %d succeeded, want a refusal", i)
					}
				case <-time.After(5 * time.Second):
					t.Fatalf("late call %d never returned", i)
				}
			}
		})
	}
}

// A handler that captured the response headers (the cookie among them) before
// a refused StreamWriter send, ignores the refusal and tries again, on the
// same writer or on a second one taken from the Context, sends nothing: the
// writer stays refused, and the error handler answers.
func TestSessionRefusedStreamWriterStaysRefused(t *testing.T) {
	engines := matrixEngines()
	if testing.Short() {
		engines = engines[:1]
	}
	for _, e := range engines {
		for _, h2 := range []bool{false, true} {
			if testing.Short() && h2 {
				continue
			}
			t.Run(fmt.Sprintf("%s/h2=%v", engineName(e), h2), func(t *testing.T) {
				st := newLeakStore(time.Millisecond)
				st.fail.Store(true)
				cfg := celeris.Config{Engine: e, Workers: 2, Protocol: celeris.HTTP1}
				if h2 {
					cfg.Protocol = celeris.H2C
				}
				base := startServerWith(t, cfg, func(s *celeris.Server) {
					s.Use(New(Config{Store: st, ErrorHandler: func(c *celeris.Context, err error) error {
						return c.String(503, "answered: %v", err)
					}}))
					s.GET("/w", func(c *celeris.Context) error {
						FromContext(c).Set("seen", ".")
						hdrs := streamHeaders(c) // the cookie is in it
						sw := c.StreamWriter()
						_ = sw.WriteHeader(200, hdrs) // refused: the save failed
						err := sw.WriteHeader(200, hdrs)
						_, _ = sw.Write([]byte("x"))
						// A second writer is the refused one: it sends nothing either.
						if sw2 := c.StreamWriter(); sw2 != nil {
							_ = sw2.WriteHeader(200, hdrs)
							_, _ = sw2.Write([]byte("y"))
						}
						return err
					})
				})
				resp, err := matrixClient(t, h2).Get(base + "/w")
				if err != nil {
					t.Fatal(err)
				}
				body, _ := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if resp.StatusCode != 503 || !strings.HasPrefix(string(body), "answered: store down") {
					t.Errorf("got %d %q, want the error handler's 503", resp.StatusCode, body)
				}
				if sc := resp.Header.Values("Set-Cookie"); len(sc) != 0 {
					t.Errorf("Set-Cookie %q for an id the store never received", sc)
				}
			})
		}
	}
}
