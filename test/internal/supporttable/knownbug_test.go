package supporttable

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// fakeT records what RunKnownBug reports, so the tests can look at a failure
// without failing themselves. Fatal ends the calling goroutine, as it does on
// a *testing.T.
type fakeT struct {
	mu     sync.Mutex
	errors []string
	logs   []string
	failed bool
}

func (f *fakeT) Helper() {}
func (f *fakeT) Logf(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.logs = append(f.logs, fmt.Sprintf(format, args...))
}
func (f *fakeT) Errorf(format string, args ...any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failed = true
	f.errors = append(f.errors, fmt.Sprintf(format, args...))
}
func (f *fakeT) Fatal(args ...any) {
	f.Errorf("%s", fmt.Sprint(args...))
	runtime.Goexit()
}
func (f *fakeT) Fatalf(format string, args ...any) {
	f.Errorf(format, args...)
	runtime.Goexit()
}

// run calls RunKnownBug the way a test does: in its own goroutine, so a Fatal
// of the show mode ends that goroutine and not the test of this file.
func run(t *testing.T, bug string, show bool, body func(T)) *fakeT {
	t.Helper()
	f := &fakeT{}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		RunKnownBug(f, bug, show, body)
	}()
	wg.Wait()
	return f
}

const bug = "B2 a classified cell"

// A classified cell that passes is the stale direction: the run must fail,
// in the default build and under the bug tag.
func TestClassifiedCellThatPassesFails(t *testing.T) {
	for _, show := range []bool{false, true} {
		f := run(t, bug, show, func(T) {})
		if !f.failed || len(f.errors) != 1 || !strings.Contains(f.errors[0], "classified as a known bug (B2 a classified cell) but it passes") {
			t.Errorf("show=%v: a passing classified cell did not fail the run: errors %q", show, f.errors)
		}
	}
}

// A classified cell that fails is what the classification says: the default
// build records it and passes; the bug tag shows the failure.
func TestClassifiedCellThatFailsIsExpected(t *testing.T) {
	f := run(t, bug, false, func(c T) { c.Fatalf("got %d, want %d", 1, 2) })
	if f.failed {
		t.Fatalf("default build: an expected failure failed the run: %q", f.errors)
	}
	if len(f.logs) != 1 || !strings.Contains(f.logs[0], "got 1, want 2") {
		t.Fatalf("default build: the failure is not logged: %q", f.logs)
	}

	f = run(t, bug, true, func(c T) { c.Fatal("wrong value") })
	if !f.failed || len(f.errors) != 1 || f.errors[0] != "wrong value" {
		t.Fatalf("bug tag: the failure of the cell is not shown as a failure: %q", f.errors)
	}
	for _, e := range f.errors {
		if strings.Contains(e, "passes") {
			t.Fatalf("bug tag: a failing cell is reported as stale: %q", e)
		}
	}
}

// Errorf in a body counts as a failure too (a body may keep going after one).
func TestClassifiedCellThatReportsWithErrorf(t *testing.T) {
	f := run(t, bug, false, func(c T) { c.Errorf("one"); c.Errorf("two") })
	if f.failed {
		t.Fatalf("an Errorf of the body failed the run in the default build: %q", f.errors)
	}
}
