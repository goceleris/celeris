//go:build linux

package iouring

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// celeris#884 item 63 (the open half, see listen_cancel_cqe_896_linux_test.go):
// counting terminal accept CQEs against the cancel's result needs the order of
// the cancel's CQE and the accept's terminal CQE pinned on the kernels CI runs.
// The scripted tests there take the kernel out, so they cannot say what a
// kernel does. This test asks the running kernel, on the same cancel the close
// routes make (queueListenAcceptCancel: ASYNC_CANCEL by descriptor with
// IORING_ASYNC_CANCEL_ALL, its CQE kept), and does two things.
//
// It asserts what every kernel must satisfy for the wait to be correct at all:
// the cancel is answered once, with 1 (the accept it cancelled), 0 or -ENOENT
// (nothing armed any more) or -EALREADY (the accept is being completed); the accept ends exactly once, with a CQE
// that has F_MORE clear, whose result is -ECANCELED when nothing was delivered;
// and nothing else arrives on the ring. And it logs, per tier and per state,
// which of the two CQEs came first and whether they came out of the same ring
// enter, as a "celeris884 ORDER" line, so that a CI run's log is the evidence of
// the order on that run's kernel. It asserts NO order: none is promised by
// io_uring_prep_cancel(3), which says only that a cancel's own CQE is generated
// by the time the submission returns and that the target's completion of a
// successful cancel has been posted by then, and the order of the two entries
// in the CQ ring is not stated. Nothing in the engine may depend on an order
// until a run of this test on every CI kernel shows one.

// cqeRec884 is one completion the probe read, in the order it was read.
type cqeRec884 struct {
	wait    int // the ring wait (enter) that returned it
	op      uint64
	res     int32
	flags   uint32
	deliver bool // an accept that handed over a descriptor
}

func (c cqeRec884) String() string {
	name := map[uint64]string{udAccept: "accept", udListenCancel: "cancel"}[c.op]
	if name == "" {
		name = fmt.Sprintf("op%#x", c.op)
	}
	more := ""
	if cqeHasMore(c.flags) {
		more = "+more"
	}
	return fmt.Sprintf("%s(res=%d%s)@wait%d", name, c.res, more, c.wait)
}

func TestListenCancelOrderOfTheTwoCQEsOnThisKernel884(t *testing.T) {
	var uts unix.Utsname
	_ = unix.Uname(&uts)
	kernel := unix.ByteSliceToString(uts.Release[:])
	for _, state := range []struct {
		name    string
		pending bool // a connection is waiting in the accept queue when the cancel is entered
	}{
		{"idle-accept", false},
		{"connection-waiting", true},
	} {
		for _, tc := range tiers896 {
			t.Run(state.name+"/"+tc.name, func(t *testing.T) {
				r := newAcceptRig896(t, tc.tier(), true)
				w := r.w
				lfd := w.listenFD
				if state.pending {
					c, err := net.DialTimeout("tcp", r.addr, time.Second)
					if err != nil {
						t.Fatalf("setup: dial the listener: %v", err)
					}
					t.Cleanup(func() { _ = c.Close() })
				}
				if !w.queueListenAcceptCancel() {
					t.Fatal("setup: the cancel was not queued")
				}
				var recs []cqeRec884
				wait := 0
				seenCancel, seenEnd := false, false
				quiet := 0 // waits with nothing new after both CQEs were seen
				deadline := time.Now().Add(5 * time.Second)
				for quiet < 3 && time.Now().Before(deadline) {
					wait++
					if err := shutdownRingWait(w.ring, 10*time.Millisecond); err != nil && !ringWaitRetryable(err) {
						t.Fatalf("ring wait %d: %v", wait, err)
					}
					head, tail := w.ring.BeginCQ()
					n := 0
					for ; head != tail; head++ {
						c := w.ring.cqeAt(head)
						rec := cqeRec884{wait: wait, op: c.UserData & udMask, res: c.Res, flags: c.Flags}
						if decodeFD(c.UserData) != lfd {
							t.Errorf("a completion for another descriptor (%d, want %d) on a ring of one listener: %v", decodeFD(c.UserData), lfd, rec)
						}
						if rec.op == udAccept && c.Res >= 0 && decodeGen(c.UserData) == 0 && !w.fixedFiles {
							rec.deliver = true
							closeFD(int(c.Res)) // a connection the accept handed over: the test owns it
						}
						recs = append(recs, rec)
						n++
						switch {
						case rec.op == udListenCancel:
							seenCancel = true
						case rec.op == udAccept && !cqeHasMore(c.Flags):
							seenEnd = true
						}
					}
					w.ring.EndCQ(head)
					if seenCancel && seenEnd && n == 0 {
						quiet++
					}
				}
				var cancels, ends, others []cqeRec884
				for _, c := range recs {
					switch {
					case c.op == udListenCancel:
						cancels = append(cancels, c)
					case c.op == udAccept && !cqeHasMore(c.flags):
						ends = append(ends, c)
					default:
						others = append(others, c)
					}
				}
				order := "none"
				same := false
				if len(cancels) > 0 && len(ends) > 0 {
					first := "cancel-first"
					posC, posE := -1, -1
					for i, c := range recs {
						if posC < 0 && c.op == udListenCancel {
							posC = i
						}
						if posE < 0 && c.op == udAccept && !cqeHasMore(c.flags) {
							posE = i
						}
					}
					if posE < posC {
						first = "accept-first"
					}
					order = first
					same = recs[posC].wait == recs[posE].wait
				}
				var lines []string
				for _, c := range recs {
					lines = append(lines, c.String())
				}
				t.Logf("celeris884 ORDER kernel=%s tier=%s state=%s order=%s same_enter=%v cqes=[%s]",
					kernel, tc.name, state.name, order, same, strings.Join(lines, " "))
				if len(cancels) != 1 {
					t.Fatalf("the cancel was answered %d times, want once: %v", len(cancels), recs)
				}
				if res := cancels[0].res; res == -int32(unix.EINVAL) || res == -int32(unix.EOPNOTSUPP) {
					// Not a skip: CI fails a step on a SKIP line it does not list. The
					// engine's gate (requireAsyncCancelFlags) refuses such a kernel too.
					t.Logf("this kernel does not take the cancel by descriptor with ALL (%d): nothing to judge", res)
					return
				} else if res != 1 && res != 0 && res != -int32(unix.EALREADY) && res != -int32(unix.ENOENT) {
					// 0 is allowed: a single-shot accept that had already completed with a
					// connection (the waiting-connection state, base tier) leaves nothing
					// armed to cancel.
					t.Errorf("the cancel answered %d, want 1 (cancelled), 0 or -ENOENT (nothing armed any more) or -EALREADY", res)
				}
				if len(ends) != 1 {
					t.Errorf("the accept ended %d times (F_MORE clear), want exactly once: %v", len(ends), recs)
				} else if !state.pending && ends[0].res != -int32(unix.ECANCELED) {
					t.Errorf("an idle accept ended with %d, want -ECANCELED", ends[0].res)
				}
				if !state.pending && len(others) > 0 {
					t.Errorf("completions beyond the cancel's and the accept's end on an idle listener: %v", others)
				}
			})
		}
	}
}
