//go:build linux

package epoll

// celeris#1636: a lowerNextDue made during the walk survives the store at the
// walk's end. checkTimeouts stored its own answer in nextDue, so a deadline
// armed or moved while the walk ran (lowerNextDue from a hook the walk reaches)
// was overwritten. No hook the walk reaches does that for a conn it can skip
// today; the store now keeps the earlier of the two, so a later one cannot be
// lost. The lowering is made through testHookCheckTimeouts, which runs inside
// checkTimeouts after the walk has begun.

import (
	"testing"
	"time"

	"github.com/goceleris/celeris/internal/mono"
	"github.com/goceleris/celeris/internal/resource"
)

func TestALoweringMadeDuringTheWalkSurvivesItsStore1636(t *testing.T) {
	// The clock stands still, so the walk reads s0 and its own answer is exact:
	// one idle connection a second into a 10 s IdleTimeout, so the horizon, a
	// second after the walk.
	t.Cleanup(mono.SetManual(mono.NewManual()))
	s0 := mono.Now()
	walkAnswer := s0 + int64(time.Second)

	for _, tc := range []struct {
		name   string
		before int64 // nextDue before the walk (the last walk's answer, or a lowering made between walks)
		lower  int64 // the lowerNextDue made during the walk; 0 for none
		want   int64
	}{
		{
			name: "a lowering earlier than the walk's answer is kept",
			// Red before celeris#1636: the store replaced it with the walk's answer.
			before: walkAnswer,
			lower:  s0 + int64(100*time.Millisecond),
			want:   s0 + int64(100*time.Millisecond),
		},
		{
			name:   "a lowering to the walk's own instant is kept",
			before: walkAnswer,
			lower:  s0,
			want:   s0,
		},
		{
			name:   "a lowering later than the walk's answer gives way to it",
			before: walkAnswer,
			lower:  s0 + int64(5*time.Second),
			want:   walkAnswer,
		},
		{
			name: "no lowering: the walk's answer, as before",
			// The last walk's answer, in the past (the reason this walk is
			// made), is not a lowering made during this one: keeping it would
			// make every tick walk.
			before: s0 - int64(time.Second),
			want:   walkAnswer,
		},
		{
			name: "a lowering made before the walk is the walk's to replace",
			// A clock started between two walks lowered nextDue to now; this
			// walk dates what that clock needs itself.
			before: s0,
			want:   walkAnswer,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := dueLoop1430(resource.Config{IdleTimeout: 10 * time.Second}, dueConn1430(s0-int64(time.Second), 3))
			l.nextDue = tc.before
			hooked := 0
			h := func(hl *Loop) {
				if hl != l { // a loop of an earlier engine of the package winding down
					return
				}
				hooked++
				if tc.lower != 0 {
					l.lowerNextDue(tc.lower)
				}
			}
			testHookCheckTimeouts.Store(&h)
			defer testHookCheckTimeouts.Store(nil)
			l.checkTimeouts()
			if hooked != 1 {
				t.Fatalf("the hook ran %d times in one walk, want 1", hooked)
			}
			if len(l.liveConns) != 1 {
				t.Fatalf("the walk closed the connection: the row is built to close none")
			}
			if l.nextDue != tc.want {
				t.Errorf("nextDue is lastSweep + %v after the walk, want lastSweep + %v",
					time.Duration(l.nextDue-l.lastSweep), time.Duration(tc.want-l.lastSweep))
			}
		})
	}
}
