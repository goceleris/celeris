"""Which entries of a published benchmark cell are web frameworks.

The README compares celeris with web frameworks only, so libraries are not ranked and net/http is the baseline.

LIB_IDS, STDLIB_IDS and the rule in kind() are the benchmark site's: goceleris/docs, src/lib/results/taxonomy.ts
(LIB_IDS, STDLIB_IDS, adapterKind), as of commit 7f76e18. Keep the two in step. As on the site, an entry in neither
list counts as a web framework, so a new library must be added to both before a run that measures it is published.
"""

LIB_IDS = frozenset({
    "gnet-h1", "fasthttp-h1", "nbio-h1", "gorilla_ws",
    "hyper", "hyper-h2", "h2o", "lithium", "uws", "bunraw",
})
STDLIB_IDS = frozenset({"stdhttp-h1", "stdhttp-h2", "stdhttp-hybrid"})


def kind(entry):
    """"framework", "lib", "stdlib" or "baseline" for one entry of a summary.json "benchmarks" list."""
    name = entry["name"]
    # celeris's own earlier release, published when a run has baseline=true: a control, not another framework
    if entry.get("category") == "celeris-baseline":
        return "baseline"
    if entry.get("category") == "celeris" or name.startswith("celeris"):
        return "framework"
    if name in STDLIB_IDS:
        return "stdlib"
    if name in LIB_IDS:
        return "lib"
    return "framework"


def rank_web_frameworks(benchmarks, scenario):
    """[(framework, (rps, configuration, language))], fastest first: the best configuration of each web framework."""
    best = {}
    for e in benchmarks:
        v = e["saturation_mode_rps"].get(scenario)
        if v and kind(e) == "framework" and v > best.get(e["framework"], (0,))[0]:
            best[e["framework"]] = (v, e["name"], e["language"])
    return sorted(best.items(), key=lambda kv: -kv[1][0])


def best_stdlib(benchmarks, scenario):
    """(rps, configuration, language) of the fastest net/http entry, or None if the scenario has none."""
    found = [(e["saturation_mode_rps"].get(scenario), e["name"], e["language"])
             for e in benchmarks if kind(e) == "stdlib"]
    return max((f for f in found if f[0]), default=None)
