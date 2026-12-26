#!/usr/bin/env python3
"""Numbers quoted in the README's Performance section, derived from the published results in
goceleris/docs (results/<version>/<date>/<arch>/summary.json).

Usage: analyze-published-results.py <docs-clone-dir> [version [date]]   (default v1.5.8 20260829)

Method, so the counts can be judged: per scenario, the best celeris configuration is compared with the best
configuration of any other Go *framework* (fiber, gin, echo, chi, iris, hertz; gnet, fasthttp and nbio are
libraries and net/http is the stdlib, both excluded as in the docs site). Every ranking here counts web
frameworks only, by the lists in web_frameworks.py. Within 5% counts as a tie. Rows
where no other Go framework ran (the six WebSocket/SSE rows) are walkovers and are not counted. The HTTP/2 rows
and churn-close are left out of the second tally only for a run made by a loadgen older than v1.4.14, which
fixed the clients behind them (a run from v1.4.14 or later keeps them). One run per cell, so the 5% band is a
convention, not a confidence interval."""
import json, os, statistics, sys, re
sys.dont_write_bytecode = True  # no __pycache__ beside the scripts
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))  # python3 -I leaves it out
from web_frameworks import LIB_IDS, STDLIB_IDS, best_stdlib, rank_web_frameworks
root = sys.argv[1]
VERSION = sys.argv[2] if len(sys.argv) > 2 else "v1.5.8"
DATE = sys.argv[3] if len(sys.argv) > 3 else "20260829"
FIXED_IN = (1, 4, 14)  # loadgen release that fixed the h2 client (get-json-h2, post-4k-h2) and the h1 client's -close (churn-close)
OLD_CLIENT_ROWS = {"get-json-h2", "post-4k-h2", "churn-close"}
def excluded_rows(loadgen_version):
    """Rows measured by a client known to be wrong: those of a run by a loadgen older than FIXED_IN. A missing or
    unparsable version is treated as old, so the rows stay out rather than in on a guess."""
    m = re.match(r"v?(\d+)\.(\d+)\.(\d+)", str(loadgen_version or ""))
    if m and tuple(int(x) for x in m.groups()) >= FIXED_IN:
        return set()
    return OLD_CLIENT_ROWS
STDCEL = {"celeris-std-h1"}  # the std-engine configuration of celeris, left out of the "native" tally
for arch in ("x86_64","arm64"):
    d = json.load(open(f"{root}/results/{VERSION}/{DATE}/{arch}/summary.json"))
    bc = d["benchmark_config"]
    print(f"=== {arch}: {d['host_arch_pair']} run {bc['started_at']}..{bc['finished_at']} runs={bc['runs']} duration={bc['duration']/1e9:.0f}s warmup={bc['warmup']/1e9:.0f}s loadgen={bc.get('loadgen_version')} servers={len(d['benchmarks'])}")
    B = {e["name"]: e for e in d["benchmarks"]}
    scn = sorted({s for e in d["benchmarks"] for s in e["saturation_mode_rps"]})
    cel = {n:e for n,e in B.items() if e["framework"]=="celeris"}
    # best per web framework on the hero row
    row = "get-simple-1024c"
    rank = rank_web_frameworks(d["benchmarks"], row)
    print(f"hero row {row}: {len(rank)} web frameworks with data")
    for i,(fw,(v,n,_)) in enumerate(rank[:12],1): print(f"  {i:2d} {fw:16s} {v:12.0f} {n}")
    cel_v = dict(rank).get("celeris", (0,))[0]
    nxt = next(((fw, r) for fw, r in rank if fw != "celeris"), None)
    if cel_v and nxt:
        print(f"  next web framework: {nxt[0]} {nxt[1][0]:.0f} {nxt[1][1]}  celeris/next {cel_v/nxt[1][0]:.3f}")
    nh = best_stdlib(d["benchmarks"], row)
    if cel_v and nh:
        print(f"  net/http baseline: {nh[1]} {nh[0]:.0f}  celeris/net/http {cel_v/nh[0]:.3f}")
    print("  celeris configs:", sorted(((round(e['saturation_mode_rps'].get(row,0)),n) for n,e in cel.items()), reverse=True))
    # io_uring vs epoll per row (h1-async pair), ratio
    ratios=[]
    for s in scn:
        i = B.get("celeris-iouring-h1-async",{}).get("saturation_mode_rps",{}).get(s)
        e = B.get("celeris-epoll-h1-async",{}).get("saturation_mode_rps",{}).get(s)
        if i and e: ratios.append((i/e,s))
    r = sorted(ratios)
    print(f"iouring-h1-async / epoll-h1-async over {len(r)} rows: median {statistics.median(x for x,_ in r):.3f} min {r[0]} max {r[-1]}")
    # frameworks vs libs: per-row best celeris vs best other Go framework (the docs rule), tally
    # Two tallies: "native" counts only the epoll, io_uring and adaptive configurations of celeris (the README numbers);
    # "incl-std" also counts celeris-std-h1, as the docs site does. On driver-redis-pipeline the best configuration is the std engine.
    for MODE in ("native", "incl-std"):
        def lang(n): return B[n]["language"]
        wins=ties=loss=walk=0
        detail=[]
        for s in scn:
            bc_=max((e["saturation_mode_rps"].get(s,0) for n,e in cel.items() if MODE=="incl-std" or e["name"] not in STDCEL), default=0)
            rivals=[(e["saturation_mode_rps"].get(s,0),n) for n,e in B.items() if e["language"]=="go" and e["framework"]!="celeris" and n not in LIB_IDS and n not in STDLIB_IDS]
            rv,rn = max(rivals, default=(0,""))
            if bc_<=0: continue
            if rv<=0: walk+=1; detail.append((s,"walkover")); continue
            ratio=bc_/rv
            k = "win" if ratio>1.05 else ("loss" if ratio<0.95 else "tie")
            detail.append((s,k,round(ratio,3),rn))
            wins+= k=="win"; ties+= k=="tie"; loss+= k=="loss"
        EXCL = excluded_rows(bc.get("loadgen_version"))
        t={"win":0,"tie":0,"loss":0}
        for x in detail:
            if x[0] in EXCL or x[1]=="walkover": continue
            t[x[1]]+=1
        print(MODE, "same, excluding", sorted(EXCL) or "no rows", "and walkovers:", t, "rows", sum(t.values()))
        drv=[x for x in detail if x[0].startswith("driver-")]
        print(MODE, "driver rows:", {k:sum(1 for x in drv if x[1]==k) for k in ("win","tie","loss")}, "of", len(drv))
        print(MODE, f"Go-framework comparison (best celeris config vs best other Go framework, +-5% = tie, single run): win {wins} tie {ties} loss {loss} walkover {walk} rows {len(scn)}")
        for x in detail: print("   ",x)

# ---- spread over every published cell of the version: how much the same quantities move between runs.
import glob
print("\n=== every published cell of", VERSION)
for path in sorted(glob.glob(f"{root}/results/{VERSION}/*/*/summary.json")):
    d = json.load(open(path))
    B = d["benchmarks"]; cel = {n: e for n, e in B.items()} if False else None
    Bn = {e["name"]: e for e in B}
    celc = [e for e in B if e["framework"] == "celeris" and e["name"] not in STDCEL]  # native engines only, as above
    scn = sorted({s for e in B for s in e["saturation_mode_rps"]})
    rank = rank_web_frameworks(B, "get-simple-1024c")
    cel_v = dict(rank).get("celeris", (0,))[0]
    nxt = next(((fw, r) for fw, r in rank if fw != "celeris"), None)
    hero = f"hero celeris/{nxt[0]} {cel_v / nxt[1][0]:.3f}" if cel_v and nxt else "hero n/a"
    EXCL = excluded_rows(d["benchmark_config"].get("loadgen_version"))
    t = {"win": 0, "tie": 0, "loss": 0}; drv = {"win": 0, "tie": 0, "loss": 0}
    for s in scn:
        if s in EXCL: continue
        bc_ = max((e["saturation_mode_rps"].get(s, 0) for e in celc), default=0)
        rv = max((e["saturation_mode_rps"].get(s, 0) for e in B if e["language"] == "go" and e["framework"] != "celeris"
                  and e["name"] not in LIB_IDS and e["name"] not in STDLIB_IDS), default=0)
        if bc_ <= 0 or rv <= 0: continue
        k = "win" if bc_ / rv > 1.05 else ("loss" if bc_ / rv < 0.95 else "tie")
        t[k] += 1
        if s.startswith("driver-"): drv[k] += 1
    cfg = d["benchmark_config"]
    print(f"{path.split(VERSION + '/')[1]:34s} start {cfg['started_at'][:10]}  {hero}  rows {t}  driver rows {drv}")
