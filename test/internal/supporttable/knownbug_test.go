package supporttable

import (
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// fakeT records what KnownBugs reports, so the tests can look at a failure
// without failing themselves. Fatal ends the calling goroutine, as it does on
// a *testing.T.
type fakeT struct {
	mu       sync.Mutex
	name     string
	errors   []string
	logs     []string
	failed   bool
	cleanups []func()
}

func (f *fakeT) Helper()      {}
func (f *fakeT) Name() string { return f.name }
func (f *fakeT) Cleanup(fn func()) {
	f.cleanups = append(f.cleanups, fn)
}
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
func (f *fakeT) finish() {
	for i := len(f.cleanups) - 1; i >= 0; i-- {
		f.cleanups[i]()
	}
}
func (f *fakeT) logged(sub string) bool {
	for _, l := range f.logs {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

const bug = "B2 a classified cell"

// run calls Run the way a test does: in its own goroutine, so a Fatal of the
// show mode ends that goroutine and not the test of this file.
func run(t *testing.T, k *KnownBugs, f *fakeT, show bool, body func(T)) {
	t.Helper()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		k.Run(f, bug, show, body)
	}()
	wg.Wait()
}

// testGaps: B2 is a wrong value, E1 an error that contains "no decoder", N a
// gap of a package that checks no kind (nil gaps are used for that).
var testGaps = []Gap{
	{ID: "B2", Release: V161, Kind: KindWrong, Summary: "wrong"},
	{ID: "E1", Release: V161, Kind: KindError, Error: "celeris: column of type time has no decoder", Match: "has no decoder", Summary: "error"},
}

func newRunner(server string, flaky map[string]string) (*KnownBugs, *fakeT) {
	f := &fakeT{name: "TestMatrix/cell"}
	return NewKnownBugs(f, server, []string{"16", "7.4", "1.6.41"}, flaky, testGaps), f
}

func TestStrictMatchesTheVersionsItWasMadeOn(t *testing.T) {
	for server, want := range map[string]bool{
		"16.13": true, "16": true, "7.4.8": true, "1.6.41": true, "valkey 9.0.3": false,
		"14.22": false, "160.1": false, "7.40.1": false, "1.6.29": false, "": false,
	} {
		k, _ := newRunner(server, nil)
		if got := k.Strict(); got != want {
			t.Errorf("Strict on %q = %v, want %v", server, got, want)
		}
	}
}

// A classified cell that passes is the stale direction: on a server the
// classification was made on, the run must fail, in the default build and under
// the bug tag.
func TestClassifiedCellThatPassesFailsOnAClassifiedServer(t *testing.T) {
	for _, show := range []bool{false, true} {
		k, f := newRunner("16.13", nil)
		run(t, k, f, show, func(T) {})
		if !f.failed || len(f.errors) != 1 || !strings.Contains(f.errors[0], "classified as a known bug (B2 a classified cell) but it passes") {
			t.Errorf("show=%v: a passing classified cell did not fail the run: errors %q", show, f.errors)
		}
	}
}

// On any other server the same cell is reported, and the summary says the run
// was report-only.
func TestClassifiedCellThatPassesIsReportedOnAnotherServer(t *testing.T) {
	for _, show := range []bool{false, true} {
		k, f := newRunner("18.3", nil)
		run(t, k, f, show, func(T) {})
		if f.failed {
			t.Fatalf("show=%v: a passing classified cell failed the run on a server the classification was not made on: %q", show, f.errors)
		}
		if !f.logged("REPORT-ONLY: this cell is classified as a known bug (B2 a classified cell) but it passes on server 18.3") {
			t.Errorf("show=%v: the cell is not reported: %q", show, f.logs)
		}
		f.finish()
		if !f.logged("known-bug summary: server 18.3, REPORT-ONLY") || !f.logged("1 classified cells, 0 failed as classified, 1 passed (reported, not failed)") {
			t.Errorf("show=%v: the summary line is missing or wrong: %q", show, f.logs)
		}
	}
}

// A classified cell that fails is what the classification says: the default
// build records it and passes; the bug tag shows the failure.
func TestClassifiedCellThatFailsIsExpected(t *testing.T) {
	k, f := newRunner("16.13", nil)
	run(t, k, f, false, func(c T) { c.Fatalf("got %d, want %d", 1, 2) })
	if f.failed {
		t.Fatalf("default build: an expected failure failed the run: %q", f.errors)
	}
	if !f.logged("got 1, want 2") {
		t.Fatalf("default build: the failure is not logged: %q", f.logs)
	}
	f.finish()
	if !f.logged("known-bug summary: server 16.13, strict: 1 classified cells, 1 failed as classified, 0 passed") {
		t.Errorf("the summary line is missing or wrong: %q", f.logs)
	}

	k, f = newRunner("16.13", nil)
	run(t, k, f, true, func(c T) { c.Fatal("wrong value") })
	if !f.failed || len(f.errors) != 1 || f.errors[0] != "wrong value" {
		t.Fatalf("bug tag: the failure of the cell is not shown as a failure: %q", f.errors)
	}
}

// Errorf in a body counts as a failure too (a body may keep going after one).
func TestClassifiedCellThatReportsWithErrorf(t *testing.T) {
	k, f := newRunner("16.13", nil)
	run(t, k, f, false, func(c T) { c.Errorf("one"); c.Errorf("two") })
	if f.failed {
		t.Fatalf("an Errorf of the body failed the run in the default build: %q", f.errors)
	}
}

// A flaky cell is reported on every server, whatever it does, with its reason.
func TestFlakyCellIsNeverStrict(t *testing.T) {
	flaky := map[string]string{"TestMatrix/cell": "depends on the pool's idle connection"}
	for _, body := range []func(T){func(T) {}, func(c T) { c.Fatal("wrong") }} {
		k, f := newRunner("16.13", flaky)
		run(t, k, f, false, body)
		if f.failed {
			t.Fatalf("a flaky cell failed the run: %q", f.errors)
		}
		if !f.logged("flaky cell (depends on the pool's idle connection)") {
			t.Errorf("the flaky cell is not reported with its reason: %q", f.logs)
		}
		f.finish()
		if !f.logged("1 flaky") {
			t.Errorf("the summary does not count the flaky cell: %q", f.logs)
		}
	}
}

// A by-design gap has no fix and no issue, and is a release value of its own.
func TestFinishAcceptsByDesignWithoutFixOrIssue(t *testing.T) {
	tbl := Table{Sections: []Section{{ID: "s", Rows: []Row{{ID: "r", Fails: []Failure{{Dest: "d", Gap: "B1", Scope: []string{"x"}}}}}}}}
	f := &fakeT{}
	Finish(f, &tbl, []Gap{{ID: "B1", Release: ByDesign, Summary: "decided"}})
	if f.failed || len(tbl.Gaps) != 1 {
		t.Fatalf("a by-design gap was refused: %q", f.errors)
	}
	f = &fakeT{}
	Finish(f, &tbl, []Gap{{ID: "B1", Release: ByDesign, Summary: "decided", Fix: "#1"}})
	if !f.failed {
		t.Fatalf("a by-design gap with a fix was accepted")
	}
}

// The failure of a classified cell is compared with the kind its gap says: this
// is the case of a guard that turns a wrong value into an error (the reviewer's
// failing test of #1553, kept). The classifier and the gap are what the builder
// of the guard must change, and the message says so.
func TestWrongValueCellThatNowErrorsFails(t *testing.T) {
	k, f := newRunner("16.13", nil)
	run(t, k, f, false, func(c T) {
		Err(c, errors.New("celeris-postgres: no binary decoder for column type time"), "Scan(string): %v", "the guard's error")
	})
	if !f.failed || len(f.errors) != 1 {
		t.Fatalf("a wrong-value cell that now returns an error stayed green: errors %q", f.errors)
	}
	for _, want := range []string{"cell TestMatrix/cell was classified as wrong-value (B2 a classified cell); now error", "no binary decoder for column type time", "update the classification"} {
		if !strings.Contains(f.errors[0], want) {
			t.Errorf("the message lacks %q: %q", want, f.errors[0])
		}
	}
}

func TestErrorCellThatNowReturnsAWrongValueFails(t *testing.T) {
	f := &fakeT{name: "TestMatrix/cell"}
	k := NewKnownBugs(f, "16.13", []string{"16"}, nil, testGaps)
	run2(t, k, f, "E1 a cell", func(c T) { c.Fatalf("got %q, want %q", "x", "y") })
	if !f.failed || !strings.Contains(f.errors[0], "was classified as error containing \"has no decoder\" (E1 a cell); now wrong-value") {
		t.Fatalf("an error cell that now returns a wrong value stayed green: %q", f.errors)
	}
}

func TestErrorCellWithAnotherMessageFails(t *testing.T) {
	f := &fakeT{name: "TestMatrix/cell"}
	k := NewKnownBugs(f, "16.13", []string{"16"}, nil, testGaps)
	run2(t, k, f, "E1 a cell", func(c T) { Err(c, errors.New("dial tcp: i/o timeout"), "Scan: %v", "dial tcp: i/o timeout") })
	if !f.failed || !strings.Contains(f.errors[0], "now error: \"dial tcp: i/o timeout\"") {
		t.Fatalf("an error cell with another message stayed green: %q", f.errors)
	}
}

func TestCellThatFailsTheWayItsGapSaysIsGreen(t *testing.T) {
	f := &fakeT{name: "TestMatrix/cell"}
	k := NewKnownBugs(f, "16.13", []string{"16"}, nil, testGaps)
	run2(t, k, f, "E1 a cell", func(c T) {
		Err(c, errors.New("celeris-postgres: scan: column of type interval (OID 1186) has no decoder in this driver"), "Scan(string): %v", "x")
	})
	run2(t, k, f, "B2 a cell", func(c T) { c.Fatalf("got %q, want %q", "x", "y") })
	if f.failed {
		t.Fatalf("cells that fail the way their gaps say failed the run: %q", f.errors)
	}
}

// On a server the classification was not made on, a change in the way a cell
// fails is reported, not failed.
func TestModeChangeIsReportedOnAnotherServer(t *testing.T) {
	f := &fakeT{name: "TestMatrix/cell"}
	k := NewKnownBugs(f, "13.1", []string{"16"}, nil, testGaps)
	run2(t, k, f, "B2 a cell", func(c T) { Err(c, errors.New("boom"), "Scan: %v", "boom") })
	if f.failed || !f.logged("REPORT-ONLY: cell TestMatrix/cell was classified as wrong-value") {
		t.Fatalf("the change is not reported or failed the run: errors %q logs %q", f.errors, f.logs)
	}
}

func run2(t *testing.T, k *KnownBugs, f *fakeT, bug string, body func(T)) {
	t.Helper()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		k.Run(f, bug, false, body)
	}()
	wg.Wait()
}

func TestFinishChecksTheKindOfAGap(t *testing.T) {
	row := Section{ID: "s", Rows: []Row{{ID: "r", Fails: []Failure{{Dest: "d", Gap: "G", Scope: []string{"x"}}}}}}
	for name, g := range map[string]Gap{
		"no kind":                   {ID: "G", Release: V161},
		"error without text":        {ID: "G", Release: V161, Kind: KindError},
		"error without match":       {ID: "G", Release: V161, Kind: KindError, Error: "e"},
		"wrong value with an error": {ID: "G", Release: V161, Kind: KindWrong, Error: "e"},
		"by design with a kind":     {ID: "G", Release: ByDesign, Kind: KindWrong},
	} {
		f := &fakeT{}
		Finish(f, &Table{Sections: []Section{row}}, []Gap{g})
		if !f.failed {
			t.Errorf("%s: accepted", name)
		}
	}
	f := &fakeT{}
	Finish(f, &Table{Sections: []Section{row}}, []Gap{{ID: "G", Release: V161, Kind: KindError, Error: "e", Match: "e"}})
	if f.failed {
		t.Errorf("a valid error gap was refused: %q", f.errors)
	}
}
