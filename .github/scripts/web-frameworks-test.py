#!/usr/bin/env python3
"""A library can never be ranked, or be "the next web framework", by the README's benchmark scripts.

Runs benchmark-hero.py and analyze-published-results.py on a made-up cell in which every library is faster than
every web framework but celeris. Standard library only, no network:

  python3 -I -B .github/scripts/web-frameworks-test.py
"""
import json
import os
import subprocess
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True
HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

from web_frameworks import LIB_IDS, STDLIB_IDS, best_stdlib, rank_web_frameworks  # noqa: E402

ROW = "get-simple-1024c"


def entry(name, framework, rps, category="", language="go"):
    return {"name": name, "framework": framework, "category": category, "language": language,
            "saturation_mode_rps": {ROW: rps}}


def cell(celeris_rps=2000.0, fiber_rps=800.0):
    benchmarks = [
        entry("celeris-epoll-h1-async", "celeris", celeris_rps, "celeris"),
        entry("celeris-iouring-h1-async", "celeris", celeris_rps - 10, "celeris"),
        entry("fiber-h1", "fiber", fiber_rps),
        entry("gin-h1", "gin", 500.0),
        entry("stdhttp-h1", "stdhttp", 400.0),
    ]
    # Every library the list names, each faster than fiber and gin.
    for i, name in enumerate(sorted(LIB_IDS)):
        benchmarks.append(entry(name, name.split("-")[0], 1900.0 - i))
    return {
        "host_arch_pair": "linux/amd64",
        "benchmark_config": {"started_at": "2000-01-01T00:00:00Z", "finished_at": "2000-01-01T01:00:00Z",
                             "runs": 1, "duration": 90_000_000_000, "warmup": 20_000_000_000,
                             "loadgen_version": "v1.4.15", "git_ref": "v0.0.0"},
        "benchmarks": benchmarks,
    }


def library_names():
    return {n.split("-")[0] for n in LIB_IDS}


def write(path, data):
    os.makedirs(os.path.dirname(path), exist_ok=True)
    with open(path, "w", encoding="utf-8") as f:
        json.dump(data, f)


def run(script, *args):
    env = dict(os.environ, PYTHONDONTWRITEBYTECODE="1")
    return subprocess.run([sys.executable, "-I", "-B", os.path.join(HERE, script), *args],
                          capture_output=True, text=True, env=env, timeout=60)


class Ranking(unittest.TestCase):
    def test_the_list_names_fasthttp(self):
        self.assertIn("fasthttp-h1", LIB_IDS)

    def test_only_web_frameworks_are_ranked(self):
        ranked = rank_web_frameworks(cell()["benchmarks"], ROW)
        self.assertEqual([fw for fw, _ in ranked], ["celeris", "fiber", "gin"])
        self.assertEqual(ranked[0][1][1], "celeris-epoll-h1-async")

    def test_an_earlier_celeris_is_not_the_next_web_framework(self):
        benchmarks = cell()["benchmarks"] + [entry("celeris-v1511-epoll-h1-async", "celeris-baseline", 1950.0, "celeris-baseline")]
        self.assertEqual([fw for fw, _ in rank_web_frameworks(benchmarks, ROW)], ["celeris", "fiber", "gin"])

    def test_net_http_is_a_baseline_not_a_rank(self):
        benchmarks = cell()["benchmarks"]
        self.assertNotIn("stdhttp", [fw for fw, _ in rank_web_frameworks(benchmarks, ROW)])
        self.assertEqual(best_stdlib(benchmarks, ROW)[1], "stdhttp-h1")
        self.assertEqual(STDLIB_IDS & LIB_IDS, frozenset())


class Chart(unittest.TestCase):
    def draw(self, data):
        with tempfile.TemporaryDirectory() as tmp:
            path = os.path.join(tmp, "summary.json")
            write(path, data)
            return run("benchmark-hero.py", path)

    def test_the_next_web_framework_is_never_a_library(self):
        r = self.draw(cell())
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("#1 of 3 web frameworks · +150% over fiber · 5.0× net/http", r.stdout)
        for name in library_names():
            self.assertNotIn(">%s<" % name, r.stdout)
            self.assertNotIn("over %s" % name, r.stdout)

    def test_a_library_faster_than_celeris_does_not_take_first_place(self):
        # fasthttp and the others run at about 1900, celeris at 1000, fiber at 800.
        r = self.draw(cell(celeris_rps=1000.0))
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertIn("#1 of 3 web frameworks · +25% over fiber", r.stdout)

    def test_a_web_framework_faster_than_celeris_stops_the_chart(self):
        r = self.draw(cell(celeris_rps=700.0))
        self.assertNotEqual(r.returncode, 0)
        self.assertIn("not first among web frameworks", r.stderr)
        self.assertEqual(r.stdout, "")


class Analysis(unittest.TestCase):
    def test_the_next_web_framework_is_never_a_library(self):
        with tempfile.TemporaryDirectory() as tmp:
            for arch in ("x86_64", "arm64"):
                write(os.path.join(tmp, "results", "v0.0.0", "20000101", arch, "summary.json"), cell())
            r = run("analyze-published-results.py", tmp, "v0.0.0", "20000101")
        self.assertEqual(r.returncode, 0, r.stderr)
        self.assertEqual(r.stdout.count("next web framework: fiber "), 2)
        self.assertEqual(r.stdout.count("3 web frameworks with data"), 2)
        self.assertEqual(r.stdout.count("hero celeris/fiber 2.500"), 2)
        for line in r.stdout.splitlines():
            for name in library_names():
                self.assertNotIn(name, line.split())


if __name__ == "__main__":
    unittest.main()
