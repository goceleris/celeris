#!/usr/bin/env python3
"""rec633-read.py: the reader of rule 2 of DECLARATION-633-CLOSING-HANDSHAKE-20261224-r2.

usage: python3 -I rec633-read.py [--traces] [--oracles LIST] DIR [DIR...]
  DIR       downloaded stress artifacts: *.log (one per process) and stalldiag/.
  --oracles the oracle tests every process must hold (default: pause,sequence).
  --traces  also read the trace of a process without failures (records, max gap).

A process is CLEAN, NOT-JUDGED (rule 2 holds: replace it, after a person has
read its trace, rule 5) or RED. Exit: 0 all CLEAN; 10 some NOT-JUDGED, at most
2 per arch, none RED; 1 any RED, or more than 2 NOT-JUDGED on an arch; 2 usage.

The trace is read through `go tool trace -d=parsed`, as a stream (its text is
never written to disk). REC633_TRACE_CMD replaces that command (tests)."""
import os, re, shlex, subprocess, sys

GAP_NS = 1_000_000_000      # rule 2a: a gap LONGER than 1.0 s
AFTER_NS = 100_000_000      # rule 2b: at most 100 ms after the gap's end
MAX_NOT_JUDGED = 2          # rule 3
ORACLES = {"pause": "TestBackpressurePauseDoesNotCancelInflightSend",
           "sequence": "TestBackpressureInboundSequenceIntegrity"}

EVENT = re.compile(r"^M=-?\d+ P=-?\d+ G=-?\d+ (\S+) Time=(\d+)(.*)$")
LOGREC = re.compile(r'Category="rec633" Message="(fail [^"]*)"')
FIELDS = re.compile(r"(\w+)=(\S+)")

def fields(s):
    return dict(FIELDS.findall(s))

def read_trace(path):
    """(records, gaps, max_gap_ns, events) or raises ValueError."""
    cmd = shlex.split(os.environ.get("REC633_TRACE_CMD", "go tool trace -d=parsed"))
    p = subprocess.Popen(cmd + [os.path.abspath(path)], stdout=subprocess.PIPE,
                         stderr=subprocess.DEVNULL, cwd="/", text=True, errors="replace")
    prev, n, maxgap, gaps, recs = None, 0, 0, [], []
    for line in p.stdout:
        if not line.startswith("M="):
            continue
        m = EVENT.match(line.rstrip("\n"))
        if not m or m.group(1) == "Sync":   # Sync is the reader's bookkeeping, no goroutine's
            continue
        t = int(m.group(2))
        n += 1
        if prev is not None and t - prev > maxgap:
            maxgap = t - prev
        if prev is not None and t - prev > GAP_NS:
            gaps.append((prev, t))
        prev = t if prev is None else max(prev, t)
        if m.group(1) == "Log":
            r = LOGREC.search(m.group(3))
            if r:
                f = fields(r.group(1))
                f["t"] = t
                recs.append(f)
    if p.wait() != 0:
        raise ValueError("trace command failed, rc=%d" % p.returncode)
    if n == 0:
        raise ValueError("no events")
    return recs, gaps, maxgap, n

def explains(gap, rec):
    """Why the gap does not explain the failed attempt, or None."""
    g0, g1 = gap
    elapsed, timeout = int(rec["elapsedNs"]), int(rec["timeoutNs"])
    start = rec["t"] - elapsed
    dead = start + timeout
    if dead < g0:
        return "deadline %.3fs before the gap" % ((g0 - dead) / 1e9)
    if dead > g1 + AFTER_NS:
        return "deadline %.3fs after the gap's end" % ((dead - g1) / 1e9)
    inside = max(0, min(dead, g1) - max(start, g0))
    if 2 * inside < timeout:
        return "only %.3fs of the attempt's %.3fs inside the gap" % (inside / 1e9, timeout / 1e9)
    return None

def judge_trace(path, oracle, want):
    """(ok, text) for one trace file against `want` failed attempts."""
    try:
        recs, gaps, maxgap, n = read_trace(path)
    except (OSError, ValueError) as e:
        return False, "unreadable: %s" % e
    recs = [r for r in recs if r.get("oracle") == oracle]
    head = "events=%d records=%d maxGap=%.3fs gaps>1s=%d" % (n, len(recs), maxgap / 1e9, len(gaps))
    if len(recs) != want:
        return False, head + ": the trace holds %d records for %d failed attempts" % (len(recs), want)
    if not gaps:
        return False, head + ": no stop of the whole process"
    why = ""
    for g in gaps:
        bad = [(r, w) for r in recs for w in [explains(g, r)] if w]
        if not bad:
            det = "; ".join("%s conn=%s elapsed=%.3fs deadline=gapStart%+.3fs" % (
                r["kind"], r["conn"], int(r["elapsedNs"]) / 1e9,
                (r["t"] - int(r["elapsedNs"]) + int(r["timeoutNs"]) - g[0]) / 1e9) for r in recs)
            return True, head + ": every attempt inside the gap of %.3fs [%s]" % ((g[1] - g[0]) / 1e9, det)
        r, w = bad[0]
        why += "; gap of %.3fs: %d of %d attempts not explained (%s conn=%s: %s)" % (
            (g[1] - g[0]) / 1e9, len(bad), len(recs), r["kind"], r["conn"], w)
    return False, head + why

def sections(lines):
    """test name -> its lines, by the last `=== RUN` seen."""
    out, cur = {}, None
    for l in lines:
        m = re.match(r"^=== (?:RUN|CONT)\s+(\S+)", l)
        if m:
            cur = m.group(1)
            out.setdefault(cur, [])
        elif re.match(r"^\s*--- (PASS|FAIL|SKIP):", l) or l.startswith(("FAIL", "ok ", "PASS")):
            cur = None
        elif cur:
            out[cur].append(l)
    return out

def count(sec, key):
    """The largest key=N of the section's verdict lines, or None."""
    vals = [int(v) for l in sec if " conns=" in l or "dialFail=" in l
            for v in re.findall(r"\b%s=(\d+)" % key, l)]
    return max(vals) if vals else None

def judge_oracle(name, sec, failed, dirs, traces):
    armed = any("rec633: armed oracle=%s " % name in l for l in sec)
    done = [l for l in sec if "rec633: done oracle=%s " % name in l]
    recl = [l for l in sec if "rec633: fail oracle=%s " % name in l]
    dial, hs = count(sec, "dialFail"), count(sec, "hsFail")
    stall = []
    for k in ("closeTimeout", "clientCloseFail", "recvStalls"):
        if count(sec, k):
            stall.append("%s=%d" % (k, count(sec, k)))
    for mark in ("WSO-STALL", "WSO-GIVEUP"):
        if any(mark in l for l in sec):
            stall.append(mark)
    if stall:
        return "RED", "close stall: " + " ".join(stall)
    if not armed or not done:
        return "RED", "recorder not armed for the whole subtest (armed=%s done=%s)" % (armed, bool(done))
    if dial is None or hs is None:
        return "RED", "no verdict line with dialFail and hsFail"
    want = dial + hs
    if any("engine shutdown did not complete" in l or "WARNING: DATA RACE" in l for l in sec):
        return "RED", "shutdown failure or data race"
    d = fields(done[-1])
    rundir = dirs.get(os.path.basename(d.get("dir", "").rstrip("/")))
    info = "triggers=%s maxAge %s" % (d.get("triggers"), " ".join(
        "%s=%s" % (k, d.get(k)) for k in ("watcher", "ticker", "loop")))
    if want == 0:
        if recl:
            return "RED", "%d failure records with dialFail=hsFail=0" % len(recl)
        if failed:
            return "RED", "the subtest failed with no dial or handshake failure; " + info
        if traces and rundir:
            for f in sorted(os.listdir(rundir)):
                if f.startswith("trace-") and f.endswith(".out"):
                    try:
                        recs, gaps, maxgap, n = read_trace(os.path.join(rundir, f))
                    except (OSError, ValueError) as e:
                        return "RED", "%s unreadable: %s" % (f, e)
                    if recs:
                        return "RED", "%s holds %d failure records in a clean subtest" % (f, len(recs))
                    info += "; %s events=%d records=0 maxGap=%.3fs" % (f, n, maxgap / 1e9)
        return "CLEAN", info
    head = "dialFail=%d hsFail=%d %s" % (dial, hs, info)
    if len(recl) != want:
        return "RED", head + "; the log holds %d failure records" % len(recl)
    if not rundir:
        return "RED", head + "; trace directory missing"
    said = []
    order = {"trace-connect.out": 0, "trace-trigger1.out": 1, "trace-trigger2.out": 2, "trace-end.out": 3}
    for f in sorted((f for f in os.listdir(rundir) if f in order), key=order.get):
        ok, text = judge_trace(os.path.join(rundir, f), name, want)
        said.append("%s: %s" % (f, text))
        if ok:
            return "NOT-JUDGED", head + "; " + said[-1]
    return "RED", head + "; " + (" | ".join(said) or "no trace file")

def main(argv):
    traces, want, roots = False, ["pause", "sequence"], []
    it = iter(argv)
    for a in it:
        if a == "--traces":
            traces = True
        elif a == "--oracles":
            want = next(it, "").split(",")
        else:
            roots.append(a)
    if not roots or any(o not in ORACLES for o in want):
        print(__doc__)
        return 2
    logs, dirs = [], {}
    for root in roots:
        for d, subs, files in os.walk(root):
            for s in subs:
                if s.startswith("stall-"):
                    dirs[s] = os.path.join(d, s)
            logs += [os.path.join(d, f) for f in files if f.endswith(".log")]
    if not logs:
        print("no *.log under", " ".join(roots))
        return 2
    tally = {}
    for path in sorted(logs):
        lines = open(path, errors="replace").read().split("\n")
        arch = next((l.split("=", 1)[1] for l in lines if l.startswith("stress-header: arch=")), None)
        arch = arch or (os.path.basename(path).split("__") + ["?"])[1]
        secs = sections(lines)
        results = []
        for o in want:
            names = [n for n in secs if n.startswith(ORACLES[o] + "/epoll")]
            if not names:
                results.append((o, "RED", "the epoll subtest did not run"))
            for n in names:
                failed = any(re.match(r"^\s*--- FAIL: %s\b" % re.escape(n), l) for l in lines)
                v, why = judge_oracle(n, secs[n], failed, dirs, traces)
                results.append((o, v, why))
        if any(l.startswith(("panic:", "fatal error:")) or "test timed out" in l for l in lines):
            results.append(("process", "RED", "panic, fatal error or go test timeout"))
        vs = [v for _, v, _ in results]
        verdict = "RED" if "RED" in vs else "NOT-JUDGED" if "NOT-JUDGED" in vs else "CLEAN"
        t = tally.setdefault(arch, {"CLEAN": 0, "NOT-JUDGED": 0, "RED": 0})
        t[verdict] += 1
        print("%s %s arch=%s" % (verdict, os.path.relpath(path, os.path.commonpath(roots) if len(roots) > 1 else roots[0]), arch))
        for o, v, why in results:
            print("    %-8s %-10s %s" % (o, v, why))
    rc = 0
    for arch, t in sorted(tally.items()):
        print("arch=%s processes=%d CLEAN=%d NOT-JUDGED=%d RED=%d%s" % (
            arch, sum(t.values()), t["CLEAN"], t["NOT-JUDGED"], t["RED"],
            "  RUN RED (more than %d not judged, rule 3)" % MAX_NOT_JUDGED if t["NOT-JUDGED"] > MAX_NOT_JUDGED else ""))
        if t["RED"] or t["NOT-JUDGED"] > MAX_NOT_JUDGED:
            rc = 1
        elif t["NOT-JUDGED"] and rc == 0:
            rc = 10
    print("REC633-READ rc=%d" % rc)
    return rc

if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
