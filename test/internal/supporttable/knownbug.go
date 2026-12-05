package supporttable

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
)

// T is the part of *testing.T a known-bug cell and RunKnownBug use. A cell body
// reports a wrong value through Fatal or Fatalf, as any other matrix cell does.
type T interface {
	Helper()
	Logf(format string, args ...any)
	Errorf(format string, args ...any)
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

// RunKnownBug runs the body of a cell that is classified as failing today and
// checks the classification against what the cell does. It is what ties the
// "fails" entries of the support tables (which are built from the classifiers
// and need no server) to a real run: a cell that is classified and passes
// fails the test, so a fix that makes the cell work cannot leave the
// classification, and the documented gap, behind.
//
// bug is the classification string of the cell. When show is false (the default
// build) the body runs against a probe: its failure is the expected outcome and
// is only logged, and the call fails the test when the body does not fail. When
// show is true (the bug build tag) the body runs against t itself, so a wrong
// read-back is a FAIL line of the run with its message, as the tag promises, and
// a body that passes fails the test with the same message.
//
// A cell that is not classified and fails stays an error: the caller runs it
// against t directly and does not come here.
func RunKnownBug(t T, bug string, show bool, body func(T)) {
	t.Helper()
	if show {
		t.Logf("known bug: %s", bug)
		p := &probe{T: t, pass: true}
		body(p)
		if p.pass {
			t.Errorf("%s", staleMessage(bug))
		}
		return
	}
	p := &probe{T: t, pass: true, quiet: true}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // Fatal ends the goroutine with Goexit, as it ends a test
		defer wg.Done()
		body(p)
	}()
	wg.Wait()
	if p.pass {
		t.Errorf("%s", staleMessage(bug))
		return
	}
	t.Logf("fails as classified (%s): %s", bug, p.msg)
}

func staleMessage(bug string) string {
	return fmt.Sprintf("this cell is classified as a known bug (%s) but it passes: the bug is fixed, so drop the classification from the classifier, drop its entry from the gap list when no cell refers to it any more, and regenerate testdata/supported.json (CELERIS_UPDATE_SUPPORT_TABLES=1, the command is in the file)", bug)
}

// probe is the T a cell body sees: it records whether the body failed. With
// quiet it keeps the failure to itself; without it, it forwards the failure to
// the test, which is how a known bug shows as FAIL under the bug build tag.
type probe struct {
	T
	pass  bool
	quiet bool
	msg   string
}

func (p *probe) fail(msg string) {
	p.pass = false
	p.msg = msg
}

func (p *probe) Fatal(args ...any) {
	p.fail(strings.TrimSpace(fmt.Sprint(args...)))
	if !p.quiet {
		p.T.Fatal(args...)
	}
	runtime.Goexit()
}

func (p *probe) Fatalf(format string, args ...any) {
	p.fail(fmt.Sprintf(format, args...))
	if !p.quiet {
		p.T.Fatalf(format, args...)
	}
	runtime.Goexit()
}

func (p *probe) Errorf(format string, args ...any) {
	p.fail(fmt.Sprintf(format, args...))
	if !p.quiet {
		p.T.Errorf(format, args...)
	}
}

func (p *probe) Logf(format string, args ...any) {
	if !p.quiet {
		p.T.Logf(format, args...)
	}
}
