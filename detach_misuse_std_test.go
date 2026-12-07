package celeris_test

// A StreamWriter or an SSE Client used after the handler returned must never
// crash the process and never reach another response.
//
// On the std engine a handler cannot keep writing after it returns (the
// documentation says to check Context.EngineSupportsAsyncDetach), and a request
// that never detached cannot either. A user who ignores that must get an error.
// These tests take the writer (detached, or not), return from the handler, and
// then call every StreamWriter method, the sse Client methods and the Context
// response methods from goroutines, over HTTP/1.1 and HTTP/2 (h2c), with varied
// timing: immediately, after a short sleep, after the client has read the whole
// response, from four goroutines at once, while the client closes the
// connection, with requests in flight together, and while the server shuts down.
//
// Every write carries its request's tag (@@T<i>@@) and the client reads every
// body: a response that holds another request's tag fails the row. Where the
// response has certainly ended (afterresponse, sleep50ms) every call must return
// an error, and a StreamWriter call must return celeris.ErrStreamEnded.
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
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
	"github.com/goceleris/celeris/middleware/sse"
)

// ddmRec tallies the outcome of every misuse call: an error, a nil return
// (a no-op or an accepted write), a panic (with its stack) or a verdict that
// broke the rule of its row.
type ddmRec struct {
	mu     sync.Mutex
	errs   map[string]int
	nils   map[string]int
	panics map[string]int
	stacks []string
	bad    map[string]int
}

func newDdmRec() *ddmRec {
	return &ddmRec{errs: map[string]int{}, nils: map[string]int{}, panics: map[string]int{}, bad: map[string]int{}}
}

// ddmKind says what a call must return once the response has ended.
type ddmKind int

const (
	ddmErr    ddmKind = iota // an error
	ddmStream                // an error that matches celeris.ErrStreamEnded
	ddmDetach                // an error that matches celeris.ErrDetached
	ddmNoop                  // a documented no-op: nil is fine
)

// call runs fn; with strict set (the response has certainly ended) the result
// must be what kind says.
func (r *ddmRec) call(name string, kind ddmKind, strict bool, fn func() error) {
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
	defer r.mu.Unlock()
	if err != nil {
		r.errs[name]++
	} else {
		r.nils[name]++
	}
	if !strict || kind == ddmNoop {
		return
	}
	switch {
	case err == nil:
		r.bad[name+": nil, want an error"]++
	case kind == ddmStream && !errors.Is(err, celeris.ErrStreamEnded):
		r.bad[name+": "+err.Error()+", want ErrStreamEnded"]++
	case kind == ddmDetach && !errors.Is(err, celeris.ErrDetached):
		r.bad[name+": "+err.Error()+", want ErrDetached"]++
	}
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
	for _, m := range []map[string]int{r.errs, r.nils, r.panics} {
		for k := range m {
			names[k] = true
		}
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
	return b.String()
}

func (r *ddmRec) badList() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var l []string
	for k, v := range r.bad {
		l = append(l, fmt.Sprintf("%s (x%d)", k, v))
	}
	sort.Strings(l)
	return l
}

var ddmTagRe = regexp.MustCompile(`@@T(\d+)@@`)

func ddmTag(i int) string { return "@@T" + strconv.Itoa(i) + "@@" }

// ddmStreamCalls calls every StreamWriter method, every payload tagged.
func ddmStreamCalls(r *ddmRec, sw *celeris.StreamWriter, strict bool, tag string) {
	if sw == nil {
		return
	}
	r.call("sw.WriteHeader", ddmStream, strict, func() error {
		return sw.WriteHeader(200, [][2]string{{"content-type", "text/event-stream"}})
	})
	r.call("sw.Write(small)", ddmStream, strict, func() error { _, err := sw.Write([]byte("data: " + tag + "\n\n")); return err })
	r.call("sw.Write(8KiB)", ddmStream, strict, func() error {
		_, err := sw.Write([]byte(tag + strings.Repeat("y", 8<<10) + tag))
		return err
	})
	r.call("sw.Write(64KiB)", ddmStream, strict, func() error {
		_, err := sw.Write([]byte(tag + strings.Repeat("z", 64<<10) + tag))
		return err
	})
	r.call("sw.Flush", ddmStream, strict, func() error { return sw.Flush() })
	// Unsent and WaitDrain exist from the stream-unsent-waitdrain change on;
	// on std they are a documented no-op (0, nil).
	if u, ok := any(sw).(interface{ Unsent() int }); ok {
		r.call("sw.Unsent", ddmNoop, strict, func() error { _ = u.Unsent(); return nil })
	}
	if w, ok := any(sw).(interface {
		WaitDrain(context.Context, int) error
	}); ok {
		r.call("sw.WaitDrain", ddmNoop, strict, func() error {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			return w.WaitDrain(ctx, 0)
		})
	}
	r.call("sw.Close", ddmStream, strict, func() error { return sw.Close() })
	r.call("sw.Write(after Close)", ddmStream, strict, func() error { _, err := sw.Write([]byte(tag)); return err })
	r.call("sw.Flush(after Close)", ddmStream, strict, func() error { return sw.Flush() })
}

// ddmContextCalls calls the Context response methods, documented to return
// ErrDetached on a detached Context (ErrResponseWritten once a StreamWriter was
// taken: an error as well).
func ddmContextCalls(r *ddmRec, c *celeris.Context, kind ddmKind, strict bool) {
	r.call("c.Blob", kind, strict, func() error { return c.Blob(200, "text/plain", []byte("x")) })
	r.call("c.JSON", kind, strict, func() error { return c.JSON(200, map[string]string{"a": "b"}) })
	r.call("c.String", kind, strict, func() error { return c.String(200, "x %d", 1) })
	r.call("c.HTML", kind, strict, func() error { return c.HTML(200, "<b>x</b>") })
	r.call("c.NoContent", kind, strict, func() error { return c.NoContent(204) })
	r.call("c.Redirect", kind, strict, func() error { return c.Redirect(302, "/x") })
}

var ddmPrepared = sse.NewPreparedEvent(sse.Event{Data: "prepared"})

// ddmSSECalls calls the SSE Client methods, every payload tagged. Close is
// documented to be safe to call again (nil).
func ddmSSECalls(r *ddmRec, cl *sse.Client, strict bool, tag string) {
	r.call("sse.Send", ddmErr, strict, func() error { return cl.Send(sse.Event{Data: tag, ID: "1", Event: "e"}) })
	r.call("sse.SendData", ddmErr, strict, func() error { return cl.SendData(tag) })
	r.call("sse.SendComment", ddmErr, strict, func() error { return cl.SendComment(tag) })
	r.call("sse.Send(64KiB)", ddmErr, strict, func() error {
		return cl.Send(sse.Event{Data: tag + strings.Repeat("q", 64<<10) + tag})
	})
	r.call("sse.WritePreparedEvent", ddmErr, strict, func() error { return cl.WritePreparedEvent(ddmPrepared) })
	r.call("sse.Close", ddmNoop, strict, func() error { return cl.Close() })
	r.call("sse.Send(after Close)", ddmErr, strict, func() error { return cl.Send(sse.Event{Data: tag}) })
	r.call("sse.reads", ddmNoop, strict, func() error {
		_ = cl.LastEventID()
		_ = cl.QueueDepth()
		_ = cl.DroppedEvents()
		_ = cl.Context().Err()
		return nil
	})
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

	readErrs, ownTags, cross int
	crossEx                  []string
}

// strict is whether the response has certainly ended when the goroutines call.
func (e *ddmEnv) strict() bool { return e.mode == "afterresponse" || e.mode == "sleep50ms" }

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
// is about to return. fns is the calls to make. done, if not nil, is called
// when all goroutines have finished; gdone is closed after it.
func (e *ddmEnv) misuse(i int, ret <-chan struct{}, fns func(), done func()) {
	gdone, respEnd := e.chans(i)
	e.mu.Lock()
	if e.started == nil {
		e.started = map[int]bool{}
	}
	e.started[i] = true
	e.mu.Unlock()
	run := func() {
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
			// keep calling while the client closes the connection, the server
			// shuts down, or the next requests arrive
			end := time.Now().Add(40 * time.Millisecond)
			for time.Now().Before(end) {
				fns()
			}
		default:
			panic("mode " + e.mode)
		}
	}
	go func() {
		run()
		if done != nil {
			done()
		}
		// a request that the client retried (its connection was cut) runs its
		// handler twice
		e.mu.Lock()
		defer e.mu.Unlock()
		select {
		case <-gdone:
		default:
			close(gdone)
		}
	}()
}

// checkBody records a body that carries another request's tag (bytes written
// by a stale goroutine of request j, read in the response of request i).
func (e *ddmEnv) checkBody(i int, body []byte, rerr error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if rerr != nil {
		e.readErrs++
	}
	for _, m := range ddmTagRe.FindAllSubmatch(body, -1) {
		j, _ := strconv.Atoi(string(m[1]))
		if j == i {
			e.ownTags++
		} else {
			e.cross++
			if len(e.crossEx) < 5 {
				e.crossEx = append(e.crossEx, fmt.Sprintf("response %d carries tag %d", i, j))
			}
		}
	}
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

// ddmRoutes: /m detaches and takes the writer; /d only detaches (the Context
// writers answer ErrDetached); /n never detaches (the mistake people make: a
// goroutine writes after the handler returned); /sse is the SSE middleware, whose
// Handler returns at once.
var ddmRoutes = []string{"/m", "/d", "/n", "/sse"}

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

// startCeleris starts a std-engine server whose routes misuse the writer from
// goroutines.
func startCeleris(t *testing.T, e *ddmEnv) (*celeris.Server, func()) {
	t.Helper()
	proto := celeris.HTTP1
	if e.proto == "h2c" {
		proto = celeris.H2C
	}
	s := celeris.New(celeris.Config{Engine: celeris.Std, Protocol: proto, Addr: "127.0.0.1:0", ShutdownTimeout: 2 * time.Second})

	s.GET("/m", func(c *celeris.Context) error {
		i, _ := strconv.Atoi(c.Query("i"))
		done := c.Detach()
		sw := c.StreamWriter()
		ret := make(chan struct{})
		e.misuse(i, ret, func() {
			ddmStreamCalls(e.rec, sw, e.strict(), ddmTag(i))
			ddmContextCalls(e.rec, c, ddmErr, e.strict())
		}, done)
		defer close(ret)
		if i%2 == 0 && sw != nil {
			if err := sw.WriteHeader(200, [][2]string{{"content-type", "text/event-stream"}}); err != nil {
				return nil
			}
			_, _ = sw.Write([]byte("data: first " + ddmTag(i) + "\n\n"))
			_ = sw.Flush()
		}
		return nil
	})
	// /d: Detach without taking the StreamWriter: the Context response methods
	// answer ErrDetached (documented).
	s.GET("/d", func(c *celeris.Context) error {
		i, _ := strconv.Atoi(c.Query("i"))
		done := c.Detach()
		ret := make(chan struct{})
		e.misuse(i, ret, func() { ddmContextCalls(e.rec, c, ddmDetach, e.strict()) }, done)
		defer close(ret)
		return nil
	})
	// /n: never detached: take the StreamWriter, return, the goroutine writes.
	s.GET("/n", func(c *celeris.Context) error {
		i, _ := strconv.Atoi(c.Query("i"))
		sw := c.StreamWriter()
		ret := make(chan struct{})
		e.misuse(i, ret, func() { ddmStreamCalls(e.rec, sw, e.strict(), ddmTag(i)) }, nil)
		defer close(ret)
		if i%2 == 0 && sw != nil {
			if err := sw.WriteHeader(200, [][2]string{{"content-type", "text/event-stream"}}); err != nil {
				return nil
			}
			_, _ = sw.Write([]byte("data: first " + ddmTag(i) + "\n\n"))
			_ = sw.Flush()
		}
		return nil
	})
	// /sse: the SSE middleware; the Handler spawns goroutines that use the
	// Client after the Handler has returned (which on std ends the stream).
	s.GET("/sse", sse.New(sse.Config{
		HeartbeatInterval: -1,
		Handler: func(cl *sse.Client) {
			i, _ := strconv.Atoi(cl.LastEventID()) // the iteration rides in Last-Event-ID
			ret := make(chan struct{})
			e.misuse(i, ret, func() { ddmSSECalls(e.rec, cl, e.strict(), ddmTag(i)) }, nil)
			defer close(ret)
			if i%2 == 0 {
				_ = cl.SendData("first " + ddmTag(i))
			}
		},
	}))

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
		defer stop()
	}
	batch := 1
	if mode == "churn" {
		batch = 8 // requests in flight together: stale goroutines overlap the next requests
	}
	one := func(i int) {
		req, _ := http.NewRequest("GET", fmt.Sprintf("http://%s%s?i=%d", e.addr, route, i), nil)
		if route == "/sse" {
			req.Header.Set("Last-Event-ID", strconv.Itoa(i))
		}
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
			cancel() // resets the stream (h2c) or closes the connection (h1)
			_ = resp.Body.Close()
			close(respEnd)
			return
		}
		body, rerr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		e.checkBody(i, body, rerr)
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
			switch {
			case mode == "shutdown":
				go one(i)
				time.Sleep(time.Duration(i%5) * time.Millisecond)
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				_ = srv.Shutdown(ctx)
				cancel()
				stop()
			case batch > 1:
				go one(i)
			default:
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
				t.Fatalf("%s %s %s run %d: misuse goroutines did not finish in 15s", proto, mode, route, i0+k)
			}
		}
	}
	t.Logf("celeris std %s %s %s: %d runs\n%s", proto, mode, route, runs, e.rec.summary())
	e.mu.Lock()
	t.Logf("TAGS %s %s %s: own=%d cross=%d readErrs=%d %v", proto, mode, route, e.ownTags, e.cross, e.readErrs, e.crossEx)
	if e.cross > 0 {
		t.Errorf("CROSS-REQUEST: %d tags of another request in a response (%s %s %s): %v", e.cross, proto, mode, route, e.crossEx)
	}
	e.mu.Unlock()
	if n := e.rec.panicCount(); n > 0 {
		for _, s := range e.rec.stacks {
			t.Log(s)
		}
		t.Errorf("%d panics after the handler returned (%s %s %s)", n, proto, mode, route)
	}
	if bad := e.rec.badList(); len(bad) > 0 {
		t.Errorf("calls after the response ended did not return the documented error (%s %s %s): %v", proto, mode, route, bad)
	}
}

func TestDetachMisuseStd(t *testing.T) {
	for _, proto := range []string{"h1", "h2c"} {
		for _, mode := range ddmModesToRun() {
			for _, route := range ddmRoutes {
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
