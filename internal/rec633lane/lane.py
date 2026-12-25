"""The hosted proof of the celeris#633 recorder (lane branch only).

proof: the reader's synthetic test; per oracle a clean run, an injected stop
       and an injected slow handshake (control), each read by rec633-read.py.
ab:    main's oracles against the recorder's, off and on, interleaved.
lint:  vet (linux, 386, arm, darwin) and golangci-lint on the package."""
import hashlib, os, platform, re, resource, statistics, subprocess, sys, tempfile, time

MAIN = "4772004ebba419c48d629b58e3698ed7a65110eb"
HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
TMP = tempfile.mkdtemp(prefix="rec633-", dir=os.environ.get("RUNNER_TEMP"))
ARCH = {"x86_64": "amd64", "aarch64": "arm64"}.get(platform.machine(), platform.machine())
PAUSE = "TestBackpressurePauseDoesNotCancelInflightSend"
SEQ = "TestBackpressureInboundSequenceIntegrity"
NAMES = {"pause": PAUSE, "sequence": SEQ}
BOTH = "^(%s|%s)$/^epoll$" % (SEQ, PAUSE)
bad = []

def say(*a):
    print(*a, flush=True)

def sh(cmd, cwd=ROOT, env=None, check=True):
    say("$", " ".join(cmd))
    r = subprocess.run(cmd, cwd=cwd, env=env)
    if check and r.returncode:
        sys.exit("failed: %s (rc=%d)" % (cmd, r.returncode))
    return r.returncode

def build(tree, out):
    sh(["go", "test", "-race", "-c", "-o", out, "./middleware/websocket"], cwd=tree)
    say("binary", os.path.basename(out), hashlib.sha256(open(out, "rb").read()).hexdigest()[:16])

def run(binary, tree, run_re, logdir, shard, extra):
    """One test process. Returns (log text, rc, wall s, cpu s)."""
    os.makedirs(logdir, exist_ok=True)
    env = {k: v for k, v in os.environ.items() if not k.startswith("CELERIS_STALLDIAG")}
    env.update(STRESS_LOG_DIR=logdir, STRESS_SHARD=str(shard), **extra)
    a = resource.getrusage(resource.RUSAGE_CHILDREN)
    t0 = time.monotonic()
    r = subprocess.run([binary, "-test.v", "-test.count=1", "-test.timeout=4m", "-test.run=" + run_re],
                       cwd=os.path.join(tree, "middleware", "websocket"), env=env,
                       stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True, errors="replace")
    wall = time.monotonic() - t0
    b = resource.getrusage(resource.RUSAGE_CHILDREN)
    log = "stress-header: arch=%s\n%s" % (ARCH, r.stdout)
    open(os.path.join(logdir, "stress__%s__%d.log" % (ARCH, shard)), "w").write(log)
    return log, r.returncode, wall, b.ru_utime + b.ru_stime - a.ru_utime - a.ru_stime

def show(log, pat):
    for l in log.split("\n"):
        if re.search(pat, l):
            say("|", l[:600])

def proof():
    sh([sys.executable, "-I", os.path.join(HERE, "rec633-synth-test.py"), os.path.join(TMP, "synth")])
    for f in ("rec633-read.py", "rec633-synth-test.py"):
        say("sha256", hashlib.sha256(open(os.path.join(HERE, f), "rb").read()).hexdigest(), f)
    binary = os.path.join(TMP, "rec.test")
    build(ROOT, binary)
    # (label, run regexp, env, reader args, wanted rc)
    cases = []
    for o, name in NAMES.items():
        one = "^%s$/^epoll$" % name
        cases += [
            ("clean-" + o, one, {"CELERIS_STALLDIAG_DUMP_ALWAYS": "1"}, ["--traces", "--oracles", o], 0),
            ("stop-" + o, one, {"CELERIS_STALLDIAG_INJECT": "stop"}, ["--oracles", o], 10),
            ("slow-" + o, one, {"CELERIS_STALLDIAG_INJECT": "slow"}, ["--oracles", o], 1),
        ]
    cases.append(("clean-both", BOTH, {}, [], 0))
    for label, run_re, extra, args, want in cases:
        say("=" * 20, label, "want reader rc", want)
        d = os.path.join(TMP, label)
        log, rc, wall, cpu = run(binary, ROOT, run_re, d, 1, dict(extra, CELERIS_STALLDIAG="1"))
        say("process rc=%d wall=%.1fs cpu=%.1fs" % (rc, wall, cpu))
        show(log, r"rec633:|--- (PASS|FAIL)|conns=|dialFail|WSO-STALL|WSO-GIVEUP|^panic|DATA RACE|longest unread|waits:")
        for base, _, files in os.walk(os.path.join(d, "stalldiag")):
            for f in sorted(files):
                p = os.path.join(base, f)
                say("| file %s %d bytes" % (os.path.relpath(p, d), os.path.getsize(p)))
                if f == "meta.txt":
                    show(open(p).read(), ".")
        r = subprocess.run([sys.executable, "-I", os.path.join(HERE, "rec633-read.py"), *args, d],
                           stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True)
        say(r.stdout.rstrip())
        got = "OK" if r.returncode == want else "UNEXPECTED"
        say("PROOF %s %s reader_rc=%d want=%d" % (got, label, r.returncode, want))
        if r.returncode != want:
            bad.append(label)
            show(log, ".")

def dur(s):
    m = re.fullmatch(r"(?:(\d+)m(?!s))?(?:([\d.]+)s)?(?:([\d.]+)ms)?(?:([\d.]+)(?:µs|us))?(?:([\d.]+)ns)?", s)
    if not m:
        return None
    mi, se, ms, us, ns = (float(x or 0) for x in m.groups())
    return mi * 60 + se + ms / 1e3 + us / 1e6 + ns / 1e9

def metrics(log, wall, cpu):
    out = {"wall_s": wall, "cpu_s": cpu}
    for o, name in NAMES.items():
        m = re.search(r"--- (PASS|FAIL): %s/epoll \(([\d.]+)s\)" % name, log)
        if m:
            out[o + "_s"] = float(m.group(2))
    for key, pat in (("pause_frames", r"clientMisaligned=\d+ framesSent=(\d+)"),
                     ("seq_frames", r"framesIn=(\d+)"), ("seq_floodDeadlines", r"floodDeadlines=(\d+)")):
        m = re.search(pat, log)
        if m:
            out[key] = float(m.group(1))
    waits = re.findall(r"waits: .*", log)
    for k in ("closeP50", "closeP99", "closeMax", "watchMaxLag"):
        vals = [dur(m.group(1)) for w in waits for m in [re.search(r"\b%s=(\S+)" % k, w)] if m]
        vals = [v for v in vals if v is not None]
        if vals:
            out[k + "_s"] = max(vals)
    return out

def ab():
    main = os.path.join(TMP, "main")
    sh(["git", "fetch", "-q", "--depth=1", "origin", MAIN])
    sh(["git", "worktree", "add", "-q", "--detach", main, MAIN])
    bins = {"main": os.path.join(TMP, "main.test"), "rec": os.path.join(TMP, "rec.test")}
    build(main, bins["main"])
    build(ROOT, bins["rec"])
    arms = [("main", "main", main, {}), ("main2", "main", main, {}), ("off", "rec", ROOT, {}),
            ("on", "rec", ROOT, {"CELERIS_STALLDIAG": "1"})]
    rows, t0 = [], time.monotonic()
    for n in range(1, 13):
        if time.monotonic() - t0 > 40 * 60:
            break
        k = (n - 1) % len(arms)
        for arm, b, tree, extra in arms[k:] + arms[:k]:
            d = os.path.join(TMP, "ab-%s-%d" % (arm, n))
            log, rc, wall, cpu = run(bins[b], tree, BOTH, d, n, extra)
            m = metrics(log, wall, cpu)
            rows.append((n, arm, rc, m))
            say("AB round=%d arm=%s rc=%d %s" % (n, arm, rc, " ".join("%s=%.6g" % kv for kv in sorted(m.items()))))
            show(log, r"rec633: (done|fail|NOT)|--- FAIL|dialFail=[1-9]|hsFail=[1-9]" if rc or arm == "on" else r"--- FAIL")
    keys = sorted({k for r in rows for k in r[3]})
    by = {(n, a): m for n, a, _, m in rows}
    rounds = sorted({r[0] for r in rows})
    say("AB rounds=%d" % len(rounds))
    for k in keys:
        line = "ABSUM %-20s" % k
        for arm, *_ in arms:
            v = [m[k] for n, a, _, m in rows if a == arm and k in m]
            if v:
                line += " %s=%.6g [%.6g,%.6g]" % (arm, statistics.median(v), min(v), max(v))
        say(line)
        ratios = "ABRATIO %-20s" % k
        for arm in ("main2", "off", "on"):
            v = [by[n, arm][k] / by[n, "main"][k] for n in rounds
                 if (n, arm) in by and (n, "main") in by and k in by[n, arm] and by[n, "main"].get(k)]
            if v:
                ratios += " %s/main=%.3f [%.3f,%.3f]" % (arm, statistics.median(v), min(v), max(v))
        say(ratios)
    for arm, *_ in arms:
        rcs = [rc for _, a, rc, _ in rows if a == arm]
        say("ABRC %s processes=%d failed=%d" % (arm, len(rcs), sum(1 for r in rcs if r)))

def lint():
    for env in ({}, {"GOARCH": "386"}, {"GOARCH": "arm"}, {"GOOS": "darwin"}):
        say("vet", env or "native")
        if sh(["go", "vet", "./middleware/websocket"], env=dict(os.environ, **env), check=False):
            bad.append("vet %s" % env)
    if sh(["go", "run", "github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.14", "run",
           "./middleware/websocket/..."], check=False):
        bad.append("golangci-lint")
    say("LINT", "OK" if not bad else bad)

{"proof": proof, "ab": ab, "lint": lint}[sys.argv[1]]()
if bad:
    sys.exit("UNEXPECTED: %s" % bad)
