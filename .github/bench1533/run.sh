#!/usr/bin/env bash
# Hosted amd64 router benchmark for #1533 (bot msg_25899aa04fbc; throwaway branch ab/bench-1533-hosted-*, never merged).
# Four arms: A = main be66c140, A2 = a second build of be66c140 from its own worktree (the control), B = #1533 head 1f3fa1d1,
# C = 98ffb967 (#1533 minus its last commit, the first-byte check). The same benchmark source in every tree: bench_test.go,
# router_bench_200_test.go (not in #1533's diff) and .github/bench1533/zz_rd1533_small_bench_test.go.txt copied in as a test file.
# ROUNDS interleaved rounds, the arm order rotated; one process per observation; -test.benchtime 500ms.
set -euo pipefail
ROUNDS=${ROUNDS:-12}
A=be66c140e655065934a04747d72957d1791dafaf
B=1f3fa1d15a7aab97fd13ded3f0be58f5c7f62c0e
C=98ffb967586702f0c38d1c2c84269bdf2d1df4e9
BENCH='^(BenchmarkRouterFind|BenchmarkRouterFindStatic|BenchmarkRouterFindCatchAll|BenchmarkRouterFind200|BenchmarkRouterFindManyRoutes|BenchmarkRD1533Small)$'
root=$(pwd); work=$RUNNER_TEMP/b1533; mkdir -p $work/bin $work/out
echo "runner: $(uname -srm), CPUs $(nproc), $(grep -m1 'model name' /proc/cpuinfo), go $(go version)"
git fetch -q origin $A $B $C
declare -A sha=([A]=$A [A2]=$A [B]=$B [C]=$C)
for arm in A A2 B C; do
  git worktree add -q --detach $work/wt-$arm ${sha[$arm]}
  cp .github/bench1533/zz_rd1533_small_bench_test.go.txt $work/wt-$arm/zz_rd1533_small_bench_test.go
  (cd $work/wt-$arm && CGO_ENABLED=0 go test -c -o $work/bin/$arm.test . )
  echo "arm $arm ${sha[$arm]:0:8} binary $(sha256sum $work/bin/$arm.test | cut -c1-16)"
done
orders=("A A2 B C" "A2 B C A" "B C A A2" "C A A2 B")
for r in $(seq 1 $ROUNDS); do
  for arm in ${orders[$(( (r - 1) % 4 ))]}; do
    $work/bin/$arm.test -test.run '^$' -test.bench "$BENCH" -test.benchtime 500ms -test.count 1 | grep -E '^Benchmark' | sed "s/^/r$r /" >> $work/out/$arm.txt
  done
  echo "round $r done $(date -u +%T)"
done
python3 - "$work/out" <<'EOF' | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
import sys, os, re, statistics as st
d = sys.argv[1]; data = {}
for arm in ("A", "A2", "B", "C"):
    for line in open(os.path.join(d, arm + ".txt")):
        m = re.match(r"r\d+ (Benchmark\S+?)(-\d+)?\s+\d+\s+([\d.]+) ns/op", line)
        if m: data.setdefault(m.group(1), {}).setdefault(arm, []).append(float(m.group(3)))
cmax = max(abs(st.median(v["A2"]) / st.median(v["A"]) - 1) for v in data.values() if "A" in v and "A2" in v)
print("## #1533 router lookups, hosted amd64: medians of %d rounds (ns/op), spread min-max" % min(len(x) for v in data.values() for x in v.values()))
print("Control C_max = largest |A2/A - 1| over all cases = %.2f %%. 'BEYOND' = |B/A - 1| > C_max.\n" % (100 * cmax))
print("| case | A main | A2 control | B head 1f3fa1d1 | C head minus last 98ffb967 | A2/A | B/A | C/A | B vs control |")
print("|---|---|---|---|---|---|---|---|---|")
for k in sorted(data):
    v = data[k]
    if not all(a in v for a in ("A", "A2", "B", "C")): continue
    md = {a: st.median(v[a]) for a in v}; sp = {a: "%.2f-%.2f" % (min(v[a]), max(v[a])) for a in v}
    rb = md["B"] / md["A"]; flag = ("BEYOND, slower" if rb > 1 else "BEYOND, faster") if abs(rb - 1) > cmax else "inside"
    print("| %s | %.2f (%s) | %.2f (%s) | %.2f (%s) | %.2f (%s) | %.4f | %.4f | %.4f | %s |" % (
        k.replace("Benchmark", ""), md["A"], sp["A"], md["A2"], sp["A2"], md["B"], sp["B"], md["C"], sp["C"], md["A2"] / md["A"], rb, md["C"] / md["A"], flag))
EOF
echo "raw lines per arm:"; wc -l $work/out/*.txt
