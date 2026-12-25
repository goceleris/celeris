#!/usr/bin/env python3
"""Synthetic test of rec633-read.py. usage: python3 -I rec633-synth-test.py FRESH_DIR
The traces are hand-written `go tool trace -d=parsed` lines; REC633_TRACE_CMD=cat."""
import os, subprocess, sys

HERE = os.path.dirname(os.path.abspath(__file__))
P = "TestBackpressurePauseDoesNotCancelInflightSend/epoll"
S = 1_000_000_000

def ev(t, extra="", kind="StateTransition"):
    return "M=1 P=0 G=5 %s Time=%d %s" % (kind, int(t), extra)

def rec(t, elapsed, timeout=5 * S, name=P, kind="hs", conn=3):
    return ev(t, 'Task=0 Category="rec633" Message="fail oracle=%s kind=%s conn=%d elapsedNs=%d timeoutNs=%d"'
              % (name, kind, conn, int(elapsed), int(timeout)), "Log")

def trace(records, gaps):
    """Events every 0.5 s from t=10 s to 30 s, none inside the gaps."""
    lines = [ev(t * S / 2) for t in range(20, 61)
             if not any(a * S < t * S / 2 < b * S for a, b in gaps)]
    lines += [ev(a * S) for a, _ in gaps] + [ev(b * S) for _, b in gaps] + records
    lines.sort(key=lambda l: int(l.split("Time=")[1].split()[0]))
    lines.insert(3, "M=-1 P=-1 G=-1 Sync Time=%d N=1" % (12 * S))
    lines.insert(5, "Stack=\n\tfoo @ 0x1")
    return "\n".join(lines) + "\n"

def log(fail=0, extra=(), armed=True, failed=False, recs=None, name=P, rundir="stall-a", closeTimeout=0, hsKey=True):
    out = ["stress-header: arch=arm64", "=== RUN   " + name.split("/")[0], "=== RUN   " + name]
    if armed:
        out.append("    x.go:1: rec633: armed oracle=%s loops=4 dir=/r/stalldiag/%s" % (name, rundir))
    out += ["    x.go:2: rec633: fail oracle=%s kind=hs conn=%d elapsedNs=1 timeoutNs=1" % (name, i)
            for i in range(fail if recs is None else recs)]
    if hsKey:
        out.append("    x.go:3: epoll: conns=96 clientCloseFail=0 closeTimeout=%d dialFail=0 hsFail=%d" % (closeTimeout, fail))
    out += list(extra)
    if armed:
        out.append("    x.go:4: rec633: done oracle=%s armed=true triggers=0 maxAgeMs watcher=1 ticker=1 loop=1 dir=/r/stalldiag/%s" % (name, rundir))
    if failed or fail:
        out += ["--- FAIL: %s (1s)" % name.split("/")[0], "    --- FAIL: %s (1s)" % name]
    else:
        out += ["--- PASS: %s (1s)" % name.split("/")[0], "    --- PASS: %s (1s)" % name]
    return "\n".join(out) + "\n"

def case(root, label, logs, traces, want_rc, want_text, args=("--oracles", "pause")):
    d = os.path.join(root, label)
    os.makedirs(d)
    for i, body in enumerate(logs, 1):
        open(os.path.join(d, "stress__arm64__%d.log" % i), "w").write(body)
    for rundir, files in traces.items():
        os.makedirs(os.path.join(d, "stalldiag", rundir))
        for f, body in files.items():
            open(os.path.join(d, "stalldiag", rundir, f), "w").write(body)
    env = dict(os.environ, REC633_TRACE_CMD="cat")
    r = subprocess.run([sys.executable, "-I", os.path.join(HERE, "rec633-read.py"), *args, d],
                       capture_output=True, text=True, env=env)
    ok = r.returncode == want_rc and want_text in r.stdout
    print("%s %s rc=%d want=%d" % ("ok  " if ok else "FAIL", label, r.returncode, want_rc))
    if not ok:
        print(r.stdout + r.stderr)
    return ok

def main():
    root = sys.argv[1]
    os.makedirs(root)  # must be fresh
    # A stop from 15 s to 22 s. A handshake begun at 15.0 s has its deadline at 20 s.
    stop = [(15, 22)]
    good = trace([rec(22.05 * S, 7.05 * S)], stop)
    one = lambda body: {"stall-a": {"trace-connect.out": body}}
    res = [
        case(root, "clean", [log()], {}, 0, "CLEAN=1"),
        case(root, "clean-with-trace", [log()], {"stall-a": {"trace-end.out": trace([], [])}}, 0,
             "records=0", ("--traces", "--oracles", "pause")),
        case(root, "clean-trace-holds-a-record", [log()], {"stall-a": {"trace-end.out": good}}, 1,
             "in a clean subtest", ("--traces", "--oracles", "pause")),
        case(root, "stop-explains", [log(fail=1)], one(good), 10, "NOT-JUDGED"),
        case(root, "no-stop", [log(fail=1)], one(trace([rec(20.6 * S, 5.5 * S)], [])), 1, "no stop of the whole process"),
        case(root, "gap-exactly-1s", [log(fail=1)], one(trace([rec(16.1 * S, 1.1 * S, 1 * S)], [(15, 16)])), 1, "no stop"),
        case(root, "deadline-100ms-after", [log(fail=1)], one(trace([rec(22.2 * S, 5.1 * S)], stop)), 10, "NOT-JUDGED"),
        case(root, "deadline-101ms-after", [log(fail=1)], one(trace([rec(22.2 * S, 5.099 * S)], stop)), 1, "after the gap's end"),
        case(root, "deadline-before-gap", [log(fail=1)], one(trace([rec(22.0 * S, 13 * S)], stop)), 1, "before the gap"),
        case(root, "half-inside-exact", [log(fail=1)], one(trace([rec(22.0 * S, 9.5 * S)], stop)), 10, "NOT-JUDGED"),
        case(root, "less-than-half", [log(fail=1)], one(trace([rec(22.0 * S, 9.51 * S)], stop)), 1, "inside the gap"),
        case(root, "two-attempts-two-gaps", [log(fail=2)],
             one(trace([rec(22.0 * S, 7 * S), rec(28.0 * S, 6 * S)], [(15, 22), (23, 27)])), 1, "not explained"),
        case(root, "count-mismatch-trace", [log(fail=2)], one(good), 1, "for 2 failed attempts"),
        case(root, "count-mismatch-log", [log(fail=2, recs=1)], one(good), 1, "log holds 1"),
        case(root, "no-trace-dir", [log(fail=1)], {}, 1, "trace directory missing"),
        case(root, "no-trace-file", [log(fail=1)], {"stall-a": {}}, 1, "no trace file"),
        case(root, "unreadable-trace", [log(fail=1)], one("garbage\n"), 1, "unreadable"),
        case(root, "second-trace-qualifies", [log(fail=1)],
             {"stall-a": {"trace-connect.out": "x\n", "trace-end.out": good}}, 10, "NOT-JUDGED"),
        case(root, "close-timeout", [log(fail=1, closeTimeout=1)], one(good), 1, "close stall"),
        case(root, "giveup-record", [log(fail=1, extra=["    x.go:9: WSO-GIVEUP epoll"])], one(good), 1, "close stall"),
        case(root, "stall-record", [log(extra=["    x.go:9: WSO-STALL epoll"])], {}, 1, "close stall"),
        case(root, "not-armed", [log(armed=False)], {}, 1, "not armed"),
        case(root, "no-verdict-line", [log(hsKey=False)], {}, 1, "no verdict line"),
        case(root, "other-failure", [log(failed=True)], {}, 1, "no dial or handshake failure"),
        case(root, "second-oracle-missing", [log()], {}, 1, "did not run", ()),
        case(root, "timeout-panic", [log(extra=["panic: test timed out after 3m0s"])], {}, 1, "timeout"),
        case(root, "two-not-judged", [log(fail=1)] * 2, one(good), 10, "NOT-JUDGED=2"),
        case(root, "three-not-judged", [log(fail=1)] * 3, one(good), 1, "rule 3"),
    ]
    print("%d/%d" % (sum(res), len(res)))
    return 0 if all(res) else 1

if __name__ == "__main__":
    sys.exit(main())
