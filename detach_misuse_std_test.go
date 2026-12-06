package celeris_test

// Misuse after Detach on the std engine must never crash the process.
//
// On std a handler cannot keep writing after it returns (the documentation
// says to check Context.EngineSupportsAsyncDetach). A user who does not check
// gets, at best, an error, and must never get a panic. These tests detach,
// return from the handler, and then call every StreamWriter method, the
// Context response methods from
// goroutines, over HTTP/1.1 and HTTP/2 (h2c), with varied timing.
//
// DDM_RUNS sets the iterations per row (default 25; 200 for a soak run);
// DDM_MODES and DDM_ROUTES narrow the rows.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// ddmRec tallies the outcome of every misuse call: an error, a nil return
// (a no-op or an accepted write) or a panic (with its stack).
type ddmRec struct {
	mu     sync.Mutex
	errs   map[string]int
	nils   map[string]int
	panics map[string]int
	stacks []string
	odd    map[string]int // ErrDetached expected, another error returned
}

func newDdmRec() *ddmRec {
	return &ddmRec{errs: map[string]int{}, nils: map[string]int{}, panics: map[string]int{}, odd: map[string]int{}}
}

func (r *ddmRec) call(name string, wantDetached bool, fn func() error) {
	defer func() {
		if p := recover(); p != nil {
			st := string(debug.Stack())
			r.mu.Lock()
			r.panics[name]++
			if len(r.stacks) < 6 {
				r.stacks = append(r.stacks, fmt.Sprintf("PANIC in %s: %v\n%s", name, p, st))
			}
			r.mu.Unlock()
		}
	}()
	err := fn()
	r.mu.Lock()
	if err != nil {
		r.errs[name]++
		// A Context whose StreamWriter was taken answers ErrResponseWritten
		// (the response is "written"): an error as well.
		if wantDetached && !errors.Is(err, celeris.ErrDetached) {
			r.odd[name+": "+err.Error()]++
		}
	} else {
		r.nils[name]++
		if wantDetached {
			r.odd[name+": nil (want ErrDetached)"]++
		}
	}
	r.mu.Unlock()
}

func (r *ddmRec) panicCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, v := range r.panics {
		n += v
	}
	return n
}

func (r *ddmRec) summary() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	names := map[string]bool{}
	for k := range r.errs {
		names[k] = true
	}
	for k := range r.nils {
		names[k] = true
	}
	for k := range r.panics {
		names[k] = true
	}
	var ks []string
	for k := range names {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	var b strings.Builder
	for _, k := range ks {
		fmt.Fprintf(&b, "  %-28s err=%-6d nil=%-6d panic=%d\n", k, r.errs[k], r.nils[k], r.panics[k])
	}
	if len(r.odd) > 0 {
		var lines []string
		for k, v := range r.odd {
			lines = append(lines, fmt.Sprintf("  UNEXPECTED(%d): %s", v, k))
		}
		sort.Strings(lines)
		b.WriteString(strings.Join(lines, "\n") + "\n")
	}
	return b.String()
}

// ddmStreamCalls calls every StreamWriter method.
func ddmStreamCalls(r *ddmRec, sw *celeris.StreamWriter) {
	if sw == nil {
		return
	}
	r.call("sw.WriteHeader", false, func() error {
		return sw.WriteHeader(200, [][2]string{{"content-type", "text/event-stream"}})
	})
	r.call("sw.Write(small)", false, func() error { _, err := sw.Write([]byte("data: x\n\n")); return err })
	r.call("sw.Write(8KiB)", false, func() error { _, err := sw.Write([]byte(strings.Repeat("y", 8<<10))); return err })
	r.call("sw.Write(64KiB)", false, func() error { _, err := sw.Write([]byte(strings.Repeat("z", 64<<10))); return err })
	r.call("sw.Flush", false, func() error { return sw.Flush() })
	// Unsent and WaitDrain exist from the #1542 head on; main has neither.
	if u, ok := any(sw).(interface{ Unsent() int }); ok {
		r.call("sw.Unsent", false, func() error { _ = u.Unsent(); return nil })
	}
	if w, ok := any(sw).(interface {
		WaitDrain(context.Context, int) error
	}); ok {
		r.call("sw.WaitDrain", false, func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			return w.WaitDrain(ctx, 0)
		})
	}
	r.call("sw.Close", false, func() error { return sw.Close() })
	r.call("sw.Write(after Close)", false, func() error { _, err := sw.Write([]byte("late")); return err })
	r.call("sw.Flush(after Close)", false, func() error { return sw.Flush() })
}

// ddmContextCalls calls the Context methods a user might call after Detach.
// The response writers are documented to return ErrDetached.
func ddmContextCalls(r *ddmRec, c *celeris.Context, strict bool) {
	r.call("c.Blob", strict, func() error { return c.Blob(200, "text/plain", []byte("x")) })
	r.call("c.JSON", strict, func() error { return c.JSON(200, map[string]string{"a": "b"}) })
	r.call("c.String", strict, func() error { return c.String(200, "x %d", 1) })
	r.call("c.HTML", strict, func() error { return c.HTML(200, "<b>x</b>") })
	r.call("c.NoContent", strict, func() error { return c.NoContent(204) })
}

// ddmEnv is one running server and its client.
type ddmEnv struct {
	t      *testing.T
	proto  string // "h1" or "h2c"
	addr   string
	client *http.Client
	rec    *ddmRec
	mode   string

	mu      sync.Mutex
	gdone   map[int]chan struct{} // misuse goroutines of request i finished
	respEnd map[int]chan struct{} // the client has read the whole response of i
	started map[int]bool          // the handler of request i ran
}

func (e *ddmEnv) chans(i int) (gdone, respEnd chan struct{}) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.gdone == nil {
		e.gdone, e.respEnd = map[int]chan struct{}{}, map[int]chan struct{}{}
	}
	if e.gdone[i] == nil {
		e.gdone[i], e.respEnd[i] = make(chan struct{}), make(chan struct{})
	}
	return e.gdone[i], e.respEnd[i]
}

// misuse runs the goroutines of one iteration. ret is closed when the handler
// is about to return. fns are the calls to make. It reports on gdone when all
// goroutines have finished and after done() (if not nil) was called.
func (e *ddmEnv) misuse(i int, ret <-chan struct{}, fns func(), done func()) {
	gdone, respEnd := e.chans(i)
	e.mu.Lock()
	if e.started == nil {
		e.started = map[int]bool{}
	}
	e.started[i] = true
	e.mu.Unlock()
	run := func(wg *sync.WaitGroup) {
		defer wg.Done()
		<-ret
		switch e.mode {
		case "immediate":
			fns()
		case "sleep5ms":
			time.Sleep(5 * time.Millisecond)
			fns()
		case "sleep50ms":
			time.Sleep(50 * time.Millisecond)
			fns()
		case "afterresponse":
			<-respEnd
			time.Sleep(time.Millisecond)
			fns()
		case "concurrent":
			var w sync.WaitGroup
			for g := 0; g < 4; g++ {
				w.Add(1)
				go func() {
					defer w.Done()
					for k := 0; k < 3; k++ {
						fns()
					}
				}()
			}
			w.Wait()
		case "clientclose", "shutdown", "churn":
			// keep calling while the client closes the connection / the
			// server shuts down
			end := time.Now().Add(40 * time.Millisecond)
			for time.Now().Before(end) {
				fns()
			}
		default:
			panic("mode " + e.mode)
		}
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		run(&wg)
		wg.Wait()
		if done != nil {
			done()
		}
		close(gdone)
	}()
}

func ddmClient(proto string) *http.Client {
	if proto == "h2c" {
		tr := &http.Transport{}
		tr.Protocols = new(http.Protocols)
		tr.Protocols.SetUnencryptedHTTP2(true) // prior-knowledge h2c
		return &http.Client{Timeout: 10 * time.Second, Transport: tr}
	}
	return &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 4}}
}

var ddmModes = []string{"immediate", "sleep5ms", "sleep50ms", "afterresponse", "concurrent", "clientclose", "churn", "shutdown"}

func ddmRuns() int {
	if v, err := strconv.Atoi(os.Getenv("DDM_RUNS")); err == nil && v > 0 {
		return v
	}
	return 25
}

func ddmModesToRun() []string {
	if v := os.Getenv("DDM_MODES"); v != "" {
		return strings.Split(v, ",")
	}
	return ddmModes
}

// startCeleris starts a std-engine server whose routes misuse the detached
// Context from goroutines. fresh servers are started per iteration in
// "shutdown" mode.
func startCeleris(t *testing.T, e *ddmEnv) (*celeris.Server, func()) {
	t.Helper()
	proto := celeris.HTTP1
	if e.proto == "h2c" {
		proto = celeris.H2C
	}
	s := celeris.New(celeris.Config{Engine: celeris.Std, Protocol: proto, Addr: "127.0.0.1:0", ShutdownTimeout: 2 * time.Second})

	// /m: Detach, take the StreamWriter, optionally send something, return;
	// goroutines then call every method (the Context ones before done()).
	s.GET("/m", func(c *celeris.Context) error {
		i, _ := strconv.Atoi(c.Query("i"))
		done := c.Detach()
		sw := c.StreamWriter()
		ret := make(chan struct{})
		e.misuse(i, ret, func() {
			ddmStreamCalls(e.rec, sw)
			ddmContextCalls(e.rec, c, false)
		}, done)
		defer close(ret)
		if i%2 == 0 && sw != nil {
			if err := sw.WriteHeader(200, [][2]string{{"content-type", "text/event-stream"}}); err != nil {
				return nil
			}
			_, _ = sw.Write([]byte("data: first\n\n"))
			_ = sw.Flush()
		}
		return nil
	})
	// /d: Detach without taking the StreamWriter: the Context response
	// methods then answer ErrDetached (documented), and a StreamWriter taken
	// afterwards by the goroutine refuses its calls.
	s.GET("/d", func(c *celeris.Context) error {
		i, _ := strconv.Atoi(c.Query("i"))
		done := c.Detach()
		ret := make(chan struct{})
		e.misuse(i, ret, func() {
			ddmContextCalls(e.rec, c, true)
		}, done)
		defer close(ret)
		return nil
	})
	ctx, cancel := context.WithCancel(context.Background())
	sdone := make(chan error, 1)
	go func() { sdone <- s.StartWithContext(ctx) }()
	for range 1000 {
		select {
		case err := <-sdone:
			t.Fatalf("server did not start: %v", err)
		default:
		}
		if a := s.Addr(); a != nil {
			e.addr = a.String()
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if e.addr == "" {
		t.Fatal("no listener")
	}
	return s, func() {
		cancel()
		select {
		case <-sdone:
		case <-time.After(20 * time.Second):
			t.Log("server did not stop in 20s")
		}
	}
}

func ddmRunCeleris(t *testing.T, proto, mode, route string) {
	runs := ddmRuns()
	e := &ddmEnv{t: t, proto: proto, rec: newDdmRec(), mode: mode, client: ddmClient(proto)}
	var stop func()
	var srv *celeris.Server
	if mode != "shutdown" {
		srv, stop = startCeleris(t, e)
		_ = srv
		defer stop()
	}
	batch := 1
	if mode == "churn" {
		batch = 8 // requests in flight together: stale goroutines overlap the next requests
	}
	one := func(i int) {
		path := fmt.Sprintf("%s?i=%d", route, i)
		req, _ := http.NewRequest("GET", "http://"+e.addr+path, nil)
		_, respEnd := e.chans(i)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		resp, err := e.client.Do(req.WithContext(ctx))
		if err != nil {
			close(respEnd)
			return
		}
		if mode == "clientclose" {
			time.Sleep(time.Duration(i%7) * time.Millisecond)
			cancel()
			_ = resp.Body.Close()
			close(respEnd)
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		close(respEnd)
	}
	for i0 := 0; i0 < runs; i0 += batch {
		if mode == "shutdown" {
			e.addr = ""
			srv, stop = startCeleris(t, e)
			e.client = ddmClient(proto)
		}
		n := min(batch, runs-i0)
		for k := 0; k < n; k++ {
			i := i0 + k
			e.chans(i)
			if mode == "shutdown" {
				go one(i)
				time.Sleep(time.Duration(i%5) * time.Millisecond)
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				_ = srv.Shutdown(ctx)
				cancel()
				stop()
			} else if batch > 1 {
				go one(i)
			} else {
				one(i)
			}
		}
		for k := 0; k < n; k++ {
			gdone, respEnd := e.chans(i0 + k)
			if mode == "shutdown" {
				// the request has ended (answered, cut or refused by the
				// shutdown); if its handler never ran there is nothing to wait for
				select {
				case <-respEnd:
				case <-time.After(10 * time.Second):
				}
				e.mu.Lock()
				ran := e.started[i0+k]
				e.mu.Unlock()
				if !ran {
					continue
				}
			}
			select {
			case <-gdone:
			case <-time.After(15 * time.Second):
				t.Errorf("%s %s %s run %d: misuse goroutines did not finish in 15s", proto, mode, route, i0+k)
				t.FailNow()
			}
		}
	}
	t.Logf("celeris std %s %s %s: %d runs\n%s", proto, mode, route, runs, e.rec.summary())
	if n := e.rec.panicCount(); n > 0 {
		for _, s := range e.rec.stacks {
			t.Log(s)
		}
		t.Errorf("%d panics after Detach on std (%s %s %s)", n, proto, mode, route)
	}
	if len(e.rec.odd) > 0 && route == "/d" {
		t.Errorf("Context response methods did not all return ErrDetached: %v", e.rec.odd)
	}
}

func TestDetachMisuseStd(t *testing.T) {
	for _, proto := range []string{"h1", "h2c"} {
		for _, mode := range ddmModesToRun() {
			for _, route := range []string{"/m", "/d"} {
				if v := os.Getenv("DDM_ROUTES"); v != "" && !strings.Contains(","+v+",", ","+route+",") {
					continue
				}
				t.Run(proto+"/"+mode+"/"+strings.TrimPrefix(route, "/"), func(t *testing.T) {
					ddmRunCeleris(t, proto, mode, route)
				})
			}
		}
	}
}
