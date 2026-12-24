//go:build linux && !race

package celeris_test

// celeris#1598, the gap row of TestKeptContextGapCallLeavesTheNextRequestExact1598
// calls a response method "in the gap, after the release". On the std engine
// c.Blob flushes inside the handler, so the client can read response 1 and fire the
// goroutine while the handler is still returning: the Context is then live, and a
// call from another goroutine that races the handler's return is the call the
// godoc leaves uncovered (celeris#1575). The goroutine therefore waits until the
// Context reads as released before it calls: kw1598WaitReleased. The linger test
// forces the window (the handler lingers until the goroutine has read the Context
// as live) and shows the row returns the engine's error once the wait is in.

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

// kw1598WaitReleased waits (at most 5 s) until the Context reads as released, then
// a moment more for the release to finish. Until the first the Context is live and
// the handler has not finished returning. The wait reads one word, the stream
// pointer, and dereferences nothing: the release writes the other fields at the
// same time, and a build without the race detector can tear a string or a slice
// read from them (a request accessor such as Host) and crash the test binary.
func kw1598WaitReleased(c *celeris.Context) {
	for deadline := time.Now().Add(5 * time.Second); !celeris.ReleasedForTest1598(c) && time.Now().Before(deadline); time.Sleep(20 * time.Microsecond) {
	}
	time.Sleep(10 * time.Millisecond)
}

// gapRow1598 is the StreamWriter row of the gap test, reporting what it returned.
func gapRow1598(c *celeris.Context, tag string) string {
	sw := c.StreamWriter()
	if sw == nil {
		return "StreamWriter() == nil"
	}
	err := sw.WriteHeader(200, [][2]string{{"x-late", tag}})
	if err == nil {
		return "WriteHeader nil"
	}
	_, werr := sw.Write([]byte(tag))
	return fmt.Sprintf("WriteHeader %v; Write %v", err, werr)
}

func TestGapLingerWaitsForRelease1598(t *testing.T) {
	s := celeris.New(celeris.Config{Engine: celeris.Std, Addr: "127.0.0.1:0"})
	fire := make(chan struct{})
	late := make(chan string, 1)
	reported := make(chan struct{}, 1)
	// inWindow reports whether the goroutine found the Context still live when it
	// was fired: the window the test is about.
	inWindow := make(chan bool, 1)
	saw := make(chan struct{})
	s.GET("/r1", func(c *celeris.Context) error {
		if err := c.Blob(200, "text/plain", []byte("r1-body")); err != nil {
			late <- "Blob: " + err.Error()
			return nil
		}
		go func(c *celeris.Context) {
			<-fire
			inWindow <- !celeris.ReleasedForTest1598(c)
			close(saw)
			kw1598WaitReleased(c)
			late <- gapRow1598(c, "@@LATE@@")
		}(c)
		reported <- struct{}{}
		// The window: the handler does not return before the goroutine has read the
		// Context, and lingers after that.
		select {
		case <-saw:
		case <-time.After(5 * time.Second):
		}
		time.Sleep(30 * time.Millisecond)
		return nil
	})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = s.StartWithListener(ln) }()
	t.Cleanup(func() { _ = s.Shutdown(t.Context()) })
	var addr string
	for range 400 {
		if a := s.Addr(); a != nil {
			addr = a.String()
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if addr == "" {
		t.Fatal("the server did not start")
	}
	resp, err := http.Get("http://" + addr + "/r1")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	<-reported
	close(fire)
	select {
	case live := <-inWindow:
		if !live {
			t.Error("the window was not hit: the Context read as released when the goroutine was fired")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the goroutine did not report the window")
	}
	select {
	case o := <-late:
		if !strings.HasPrefix(o, "WriteHeader ") || strings.HasSuffix(o, "Write <nil>") || o == "WriteHeader nil" {
			t.Errorf("the gap row after the release returned nil, want an error: %s", o)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the late call did not return")
	}
}
