//go:build race

package celeristest_test

// celeris#1575: a Context called from a second goroutine WHILE its handler
// runs, without Detach, is a data race that the Go race detector reports. The
// race-build check of #1575 covers the other window (a call after the handler
// returned: it panics); this window is the detector's, and ToHandler's guarded
// writer (#1618) relies on it: a handler that makes its StreamWriter call from
// two goroutines is misuse, and -race says so.
//
// The misuse cannot be a test that passes in the same process (the detector
// fails the test binary), so each test runs its scenario in a child process,
// the test binary itself started with -test.run for that one test and the
// variable below set, and requires the detector's report for the misuse and
// none for the correct use (the goroutine is handed the Context through
// Detach). No test here skips in a normal run.

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/goceleris/celeris"
)

const child1575Env = "CELERIS_TEST_1575_SECOND_GOROUTINE"

// second1575Scenario is what the child of each test below runs.
func second1575Scenario(t *testing.T, mode string) {
	returned := make(chan struct{})
	var h celeris.HandlerFunc
	switch mode {
	case "misuse":
		// A goroutine the handler started WITHOUT Detach writes the response
		// through the Context while the handler writes it too.
		h = func(c *celeris.Context) error {
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				if sw := c.StreamWriter(); sw != nil {
					_ = sw.WriteHeader(200, nil)
					_, _ = sw.Write([]byte("goroutine"))
				}
			}()
			if sw := c.StreamWriter(); sw != nil {
				_ = sw.WriteHeader(200, nil)
				_, _ = sw.Write([]byte("handler"))
			}
			wg.Wait()
			return nil
		}
	case "correct":
		// The goroutine is handed the Context through Detach: the handler
		// writes nothing after it, and done is called when the goroutine
		// ends.
		h = func(c *celeris.Context) error {
			done := c.Detach()
			sw := c.StreamWriter()
			go func() {
				defer done()
				_ = sw.WriteHeader(200, nil)
				_, _ = sw.Write([]byte("goroutine"))
				_ = sw.Close()
			}()
			return nil
		}
	default:
		t.Fatalf("unknown mode %q", mode)
	}
	url := tohandler1615Serve(t, returned, h)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if mode == "correct" {
		// The detached goroutine's writes reached the client: a refused write
		// would also end with no race report.
		if string(body) != "goroutine" {
			t.Fatalf("body %q, want %q", body, "goroutine")
		}
		select {
		case <-returned:
		case <-time.After(10 * time.Second):
			t.Fatal("ServeHTTP did not return")
		}
	}
}

// second1575Run runs the test named test in a child process, in the given
// mode, and returns its output and exit error (nil for exit status 0).
func second1575Run(t *testing.T, test, mode string) (string, error) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^"+test+"$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), child1575Env+"="+mode)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("child (%s) did not end in 60 s:\n%s", mode, out)
	}
	return string(out), err
}

// The misuse fails under -race: the detector reports the Context used from
// two goroutines and the child ends with a failure.
func TestSecondGoroutineWhileTheHandlerRunsIsARace1575(t *testing.T) {
	const name = "TestSecondGoroutineWhileTheHandlerRunsIsARace1575"
	if os.Getenv(child1575Env) == "misuse" { // the child
		second1575Scenario(t, "misuse")
		return
	}
	out, err := second1575Run(t, name, "misuse")
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("the misuse child ended without a failure (err %v); output:\n%s", err, out)
	}
	if !strings.Contains(out, "=== RUN   "+name) {
		t.Fatalf("the misuse child did not run its test; output:\n%s", out)
	}
	if !strings.Contains(out, "WARNING: DATA RACE") {
		t.Fatalf("the misuse child failed without a data race report; output:\n%s", out)
	}
	// Any race would satisfy the check above: the report must name the
	// Context (today (*Context).StreamWriter, read by the goroutine and
	// written by the handler).
	if !strings.Contains(out, "celeris.(*Context)") {
		t.Fatalf("the data race report does not name celeris.(*Context); output:\n%s", out)
	}
}

// The correct use passes under -race: the goroutine is handed the Context
// through Detach, and the child ends with no report.
func TestDetachedSecondGoroutineIsNotARace1575(t *testing.T) {
	const name = "TestDetachedSecondGoroutineIsNotARace1575"
	if os.Getenv(child1575Env) == "correct" { // the child
		second1575Scenario(t, "correct")
		return
	}
	out, err := second1575Run(t, name, "correct")
	if err != nil {
		t.Fatalf("the correct-use child failed (err %v); output:\n%s", err, out)
	}
	if strings.Contains(out, "DATA RACE") {
		t.Fatalf("the correct-use child reported a data race:\n%s", out)
	}
	if !strings.Contains(out, "--- PASS: "+name) {
		t.Fatalf("the correct-use child did not pass its test; output:\n%s", out)
	}
}
