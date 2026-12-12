package celeris

import (
	"bytes"
	"context"
	"log"
	"regexp"
	"strings"
	"testing"
	"time"
)

// DIAGNOSTIC (never merged): smoke test of the promotion log (diag_promote_1690.go) on the #1690 option A2 build: each rule that promotes the unmatched
// key prints its line, and the line carries the fields the A2 mechanism read needs. Run it with -v to see the lines. The clock is the stubbed one of the 886
// tests, so window_age_ns is the stub's. Not parallel (the stub does not nest, and the log's writer is global).

func captureDiagLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return &buf
}

func diagLinesWithRule(buf *bytes.Buffer, rule string) []string {
	var out []string
	for ln := range strings.SplitSeq(buf.String(), "\n") {
		if strings.Contains(ln, "DIAGNOSTIC celeris#1690 promote ") && strings.Contains(ln, " kind=unmatched ") && strings.Contains(ln, " rule="+rule+" ") {
			out = append(out, ln)
		}
	}
	return out
}

func TestDiagPromotionLog1690A2(t *testing.T) {
	tests := []struct {
		name string
		run  func(g *budgetRig886, serve func(loop int, path string))
		rule string
		rx   string
	}{
		{"budget with a worker id", func(g *budgetRig886, serve func(int, string)) {
			serve(7, holdPrefix886+"5ms")
			g.step(20 * time.Millisecond)
			serve(7, holdPrefix886+"5ms")
		}, "budget", `trigger=budget rule=budget run_ns=\d+ threshold_ns=10000000 streak=8 count=\d+ since_prev_promote_ns=-?\d+ worker_id=7 workerid_set=true slot=7 loop_sum_ns=\d+ window_ns=100000000 window_age_ns=20000000 budget_ns=10000000`},
		{"budget with no worker id", func(g *budgetRig886, serve func(int, string)) {
			serve(-1, holdPrefix886+"5ms")
			g.step(20 * time.Millisecond)
			serve(-1, holdPrefix886+"5ms")
		}, "budget", `workerid_set=false slot=64 noid loop_sum_ns=\d+ window_ns=100000000 window_age_ns=20000000`},
		{"immediate", func(g *budgetRig886, serve func(int, string)) {
			serve(3, holdPrefix886+"12ms")
		}, "immediate", `trigger=immediate rule=immediate run_ns=\d+ threshold_ns=10000000 streak=8 count=\d+ since_prev_promote_ns=-?\d+ worker_id=3 workerid_set=true$`},
		{"streak", func(g *budgetRig886, serve func(int, string)) {
			// Eight consecutive runs over 300 us, each in a window of its own (150 ms apart), so the budget never reaches 10 ms.
			for range 8 {
				serve(2, holdPrefix886+"400us")
				g.step(150 * time.Millisecond)
			}
		}, "streak", `trigger=streak rule=streak run_ns=\d+ threshold_ns=300000 streak=8 count=\d+ since_prev_promote_ns=-?\d+ worker_id=2 workerid_set=true$`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			clock := stubNowNano(t)
			clock.Store(budgetBase886)
			buf := captureDiagLog(t)
			g := &budgetRig886{holdRig886: newHoldRig886(t), step: func(d time.Duration) { clock.Add(int64(d)) }}
			serve := func(loop int, path string) {
				st, _ := newTestStream("GET", path)
				if loop >= 0 {
					st.WorkerID = int32(loop)
					st.WorkerIDSet = true
				}
				if err := g.ra.HandleStream(context.Background(), st); err != nil {
					t.Fatalf("GET %s: %v", path, err)
				}
				st.Release()
			}
			tc.run(g, serve)
			lines := diagLinesWithRule(buf, tc.rule)
			if len(lines) != 1 {
				t.Fatalf("want one rule=%s line, got %d; log:\n%s", tc.rule, len(lines), buf.String())
			}
			t.Log(lines[0])
			if !regexp.MustCompile(tc.rx).MatchString(lines[0]) {
				t.Errorf("line does not match %s", tc.rx)
			}
			if !g.promoted() {
				t.Error("the unmatched key is not promoted")
			}
		})
	}
}
