#!/usr/bin/env bash
# Hosted amd64 router benchmark: today's main against main before #1529 and v1.5.11 (bot msg_f42b25e9e950; throwaway branch ab/bench-1533-hosted-*, never merged).
# Four arms: A = main now a8ca4dac, A2 = a second build of a8ca4dac from its own worktree (the control), B = main before #1529
# (1d4b7af1), C = v1.5.11 (1ff8feb4). The same benchmark source in every tree: bench_test.go (unchanged at all three), router_bench_200_test.go
# (ported as a file where missing) and .github/bench1533/zz_rd1533_small_bench_test.go.txt copied in as a test file.
# ROUNDS interleaved rounds, the arm order rotated; one process per observation; -test.benchtime 500ms.
set -euo pipefail
ROUNDS=${ROUNDS:-12}
A=a8ca4dac038a9a621ea432ae49f36c94866e49ec   # main now (router as after #1529)
B=1d4b7af1573eea174b01f48f6c2c2624e54101aa   # main before #1529 (#1542)
C=1ff8feb48f3b7780ed3fb5bfb994cd587509b075   # v1.5.11
BENCH='^(BenchmarkRouterFind|BenchmarkRouterFindStatic|BenchmarkRouterFindCatchAll|BenchmarkRouterFind200|BenchmarkRouterFindManyRoutes|BenchmarkRD1533Small)$'
root=$(pwd); work=$RUNNER_TEMP/b1533; mkdir -p $work/bin $work/out
echo "runner: $(uname -srm), CPUs $(nproc), $(grep -m1 'model name' /proc/cpuinfo), go $(go version)"
git fetch -q origin $A $B $C
declare -A sha=([A]=$A [A2]=$A [B]=$B [C]=$C)
for arm in A A2 B C; do
  git worktree add -q --detach $work/wt-$arm ${sha[$arm]}
  cp .github/bench1533/zz_rd1533_small_bench_test.go.txt $work/wt-$arm/zz_rd1533_small_bench_test.go
  # the 200-route benchmark does not exist before #1529's era: port the FILE (not the router) where it is missing
  [ -f $work/wt-$arm/router_bench_200_test.go ] || cp .github/bench1533/router_bench_200_test.go.txt $work/wt-$arm/router_bench_200_test.go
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
print("## router lookups against v1.5.11, hosted amd64 (A main now a8ca4dac, A2 its control, B main before #1529 1d4b7af1, C v1.5.11): medians of %d rounds (ns/op), spread min-max" % min(len(x) for v in data.values() for x in v.values()))
print("Control C_max = largest |A2/A - 1| over all cases = %.2f %%. A column 'main now against X' reads 'SLOWER' when main now is slower than X by more than C_max.\n" % (100 * cmax))
print("| case | A main now | A2 control | B before #1529 | C v1.5.11 | A2/A | A/B (now vs before #1529) | A/C (now vs v1.5.11) | main now against before #1529 | main now against v1.5.11 |")
print("|---|---|---|---|---|---|---|---|---|---|")
for k in sorted(data):
    v = data[k]
    if not all(a in v for a in ("A", "A2", "B", "C")): continue
    md = {a: st.median(v[a]) for a in v}; sp = {a: "%.2f-%.2f" % (min(v[a]), max(v[a])) for a in v}
    fl = lambda r: ("SLOWER" if r > 1 else "faster") if abs(r - 1) > cmax else "inside"
    ab, ac = md["A"] / md["B"], md["A"] / md["C"]
    print("| %s | %.2f (%s) | %.2f (%s) | %.2f (%s) | %.2f (%s) | %.4f | %.4f | %.4f | %s | %s |" % (
        k.replace("Benchmark", ""), md["A"], sp["A"], md["A2"], sp["A2"], md["B"], sp["B"], md["C"], sp["C"], md["A2"] / md["A"], ab, ac, fl(ab), fl(ac)))
EOF
echo "raw lines per arm:"; wc -l $work/out/*.txt
