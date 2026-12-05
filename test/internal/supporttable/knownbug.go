package supporttable

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
)

// T is the part of *testing.T a known-bug cell and KnownBugs use. A cell body
// reports a wrong value through Fatal or Fatalf, as any other matrix cell does.
type T interface {
	Helper()
	Name() string
	Logf(format string, args ...any)
	Errorf(format string, args ...any)
	Fatal(args ...any)
	Fatalf(format string, args ...any)
}

// Cleaner is the T of a test that can also register a cleanup: the test a
// KnownBugs is made for, which prints the summary of its cells when it ends.
type Cleaner interface {
	T
	Cleanup(func())
}

// KnownBugs runs the cells that are classified as failing today and checks
// each classification against what the cell does. It is what ties the "fails"
// entries of the support tables (built from the classifiers, with no server) to
// a real run: on a server the classification was made on, a classified cell
// that passes fails the test, so a fix that makes the cell work cannot leave the
// classification, and the documented gap, behind.
//
// A classification is made on some server versions (ClassifiedOn). The strict
// direction runs only there. On any other version a cell that passes is
// reported, with a line in the log and a count in the summary line of the run,
// and does not fail: the driver may legitimately differ on a server the
// classification was not made on. A cell in the flaky set is reported the same
// way on every version, with its reason.
type KnownBugs struct {
	server       string
	classifiedOn []string
	flaky        map[string]string
	gaps         map[string]Gap

	mu                                  sync.Mutex
	cells, failed, passed, flakyOutcome int
}

// Err fails a cell with an error that the driver or the server returned. The
// failure of a classified cell is then of kind KindError, with the error's
// text; any other failure of a cell body (a value that is not the expected one)
// is of kind KindWrong. On a *testing.T it is Fatalf.
func Err(t T, err error, format string, args ...any) {
	t.Helper()
	if e, ok := t.(interface{ failedWith(error) }); ok {
		e.failedWith(err)
	}
	t.Fatalf(format, args...)
}

// NewKnownBugs makes the runner of t. server is the version string the suite
// read from the server ("16.13", "7.4.8", "valkey 9.0.3", "1.6.41");
// classifiedOn lists the versions the classifications were made on, each matched
// as that version or as a prefix before a dot ("16" matches "16.13", "7.4"
// matches "7.4.8"); flaky maps the full name of a cell (t.Name()) to the reason
// it is not strict; gaps is the gap list of the package, which says how the
// cells of each gap fail (Kind, Match): a classified cell that still fails, but
// another way, is a stale classification as well. A nil gaps checks no kind. The
// summary line is logged when t ends.
func NewKnownBugs(t Cleaner, server string, classifiedOn []string, flaky map[string]string, gaps []Gap) *KnownBugs {
	k := &KnownBugs{server: server, classifiedOn: classifiedOn, flaky: flaky}
	if gaps != nil {
		k.gaps = map[string]Gap{}
		for _, g := range gaps {
			k.gaps[g.ID] = g
		}
	}
	t.Cleanup(func() {
		k.mu.Lock()
		defer k.mu.Unlock()
		if k.cells == 0 {
			return
		}
		mode := "strict"
		if !k.Strict() {
			mode = fmt.Sprintf("REPORT-ONLY (the classifications were made on %s)", strings.Join(k.classifiedOn, ", "))
		}
		t.Logf("known-bug summary: server %s, %s: %d classified cells, %d failed as classified, %d passed (%s), %d flaky",
			k.server, mode, k.cells, k.failed, k.passed, passedKind(k.Strict()), k.flakyOutcome)
	})
	return k
}

func passedKind(strict bool) string {
	if strict {
		return "each one a failure of the run"
	}
	return "reported, not failed"
}

// Strict reports whether the server is one the classifications were made on.
func (k *KnownBugs) Strict() bool {
	for _, v := range k.classifiedOn {
		if k.server == v || strings.HasPrefix(k.server, v+".") {
			return true
		}
	}
	return false
}

// Run runs the body of a cell classified as bug.
//
// When show is false (the default build) the body runs against a probe: its
// failure is the expected outcome and is only logged. When show is true (the
// bug build tag) the body runs against t itself, so a wrong read-back is a FAIL
// line of the run with its message, as the tag promises.
//
// A body that passes is a stale classification: on a strict server it fails the
// test with a message that names the classifier, the gap list and the regenerate
// command; elsewhere, and for a flaky cell, it is reported. So is a body that
// still fails but not the way its gap says (a wrong value that is now an error,
// an error with another message): the message names the cell, what it was
// classified as and what it is now. In the bug build the failure is the
// cell's, as the tag promises, and the way it fails is not compared.
//
// A cell that is not classified and fails is an ordinary failure: the caller
// runs it against t directly and does not come here.
func (k *KnownBugs) Run(t T, bug string, show bool, body func(T)) {
	t.Helper()
	reason, flaky := k.flaky[t.Name()]
	strict := k.Strict() && !flaky

	var p *probe
	if show && !flaky {
		t.Logf("known bug: %s", bug)
		// A wrong read-back is a FAIL line of the run, with its message; a
		// body that returns is checked below.
		p = &probe{T: t, pass: true}
		body(p)
	} else {
		p = &probe{T: t, pass: true, quiet: true}
		var wg sync.WaitGroup
		wg.Add(1)
		go func() { // Fatal ends the goroutine with Goexit, as it ends a test
			defer wg.Done()
			body(p)
		}()
		wg.Wait()
	}

	k.mu.Lock()
	k.cells++
	switch {
	case p.pass:
		k.passed++
		if flaky {
			k.flakyOutcome++
		}
	default:
		k.failed++
		if flaky {
			k.flakyOutcome++
		}
	}
	k.mu.Unlock()

	if !p.pass && !show {
		if msg := k.modeChange(t, bug, p); msg != "" {
			if strict {
				t.Errorf("%s", msg)
			} else {
				t.Logf("REPORT-ONLY: %s", msg)
			}
		}
	}

	switch {
	case p.pass && strict:
		t.Errorf("%s", staleMessage(bug))
	case p.pass && flaky:
		t.Logf("flaky cell (%s) passed: %s", reason, bug)
	case p.pass:
		t.Logf("REPORT-ONLY: this cell is classified as a known bug (%s) but it passes on server %s; the classification was made on %s", bug, k.server, strings.Join(k.classifiedOn, ", "))
	case flaky:
		t.Logf("flaky cell (%s) failed: %s: %s", reason, bug, p.msg)
	case !show:
		t.Logf("fails as classified (%s): %s", bug, p.msg)
	}
}

// modeChange compares how a classified cell failed with the way its gap says it
// fails (Kind and, for an error, Match), and describes the difference.
func (k *KnownBugs) modeChange(t T, bug string, p *probe) string {
	if k.gaps == nil {
		return ""
	}
	id, _, _ := strings.Cut(bug, " ")
	g, ok := k.gaps[id]
	if !ok || g.Kind == "" {
		return ""
	}
	now, text := KindWrong, p.msg
	if p.err != nil {
		now, text = KindError, p.err.Error()
	}
	was := g.Kind
	if g.Kind == KindError {
		was = fmt.Sprintf("%s containing %q", g.Kind, g.Match)
	}
	if now == g.Kind && (g.Kind != KindError || strings.Contains(text, g.Match)) {
		return ""
	}
	return fmt.Sprintf("cell %s was classified as %s (%s); now %s: %q: update the classification (the classifier), the gap (kind, error, summary) and regenerate testdata/supported.json", t.Name(), was, bug, now, text)
}

func staleMessage(bug string) string {
	return fmt.Sprintf("this cell is classified as a known bug (%s) but it passes: the bug is fixed, so drop or narrow the classification in the classifier (narrow it when the cell still fails on some paths, such as the no-cache ones), drop the gap's entry from the gap list when no cell refers to it any more or update its summary when it only partly flips, and regenerate testdata/supported.json (CELERIS_UPDATE_SUPPORT_TABLES=1, the command is in the file)", bug)
}

// probe is the T a cell body sees: it records whether the body failed. With
// quiet it keeps the failure to itself; without it, it forwards the failure to
// the test, which is how a known bug shows as FAIL under the bug build tag.
type probe struct {
	T
	pass  bool
	quiet bool
	msg   string
	err   error // the error the failure was about, set by Err
}

func (p *probe) failedWith(err error) { p.err = err }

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
