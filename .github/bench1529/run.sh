#!/usr/bin/env bash
# Hosted router lookup benchmark for the #1529 lookup cost (throwaway branch ab/bench-1529-arm64-*, never merged).
# Arms come from .github/bench1529/arms: one line per arm, "NAME SHA PATCH", PATCH "-" for none (a patch is applied
# to router_tree.go/router.go of that tree only; the benchmark files are the same in every tree).
# Roles: A = main now, A2 = a second build of main now from its own worktree (the control), B = main before #1529
# (1d4b7af1), C = v1.5.11 (1ff8feb4); every other arm is judged against B and C beside A.
# The same benchmark source in every tree: bench_test.go (unchanged at all three), router_bench_200_test.go
# (ported as a FILE where missing) and .github/bench1533/zz_rd1533_small_bench_test.go.txt copied in as a test file.
# ROUNDS interleaved rounds, the arm order rotated each round; one process per observation; -test.benchtime 500ms.
set -euo pipefail
ROUNDS=${ROUNDS:-12}
BENCH='^(BenchmarkRouterFind|BenchmarkRouterFindStatic|BenchmarkRouterFindCatchAll|BenchmarkRouterFind200|BenchmarkRouterFindManyRoutes|BenchmarkRD1533Small)$'
root=$(pwd); work=$RUNNER_TEMP/b1529; mkdir -p $work/bin $work/out
echo "runner: $(uname -srm), CPUs $(nproc), $(grep -m1 -E 'model name|CPU part' /proc/cpuinfo || true), $(lscpu | grep -m1 'Model name' || true), go $(go version)"
declare -A sha patch; arms=()
while read -r name s p; do
  case "$name" in ''|'#'*) continue;; esac
  arms+=("$name"); sha[$name]=$s; patch[$name]=$p
done < .github/bench1529/arms
git fetch -q origin $(printf '%s\n' "${sha[@]}" | sort -u)
for arm in "${arms[@]}"; do
  git worktree add -q --detach $work/wt-$arm ${sha[$arm]}
  if [ "${patch[$arm]}" != "-" ]; then (cd $work/wt-$arm && git apply --verbose $root/.github/bench1529/${patch[$arm]}); fi
  cp .github/bench1533/zz_rd1533_small_bench_test.go.txt $work/wt-$arm/zz_rd1533_small_bench_test.go
  [ -f $work/wt-$arm/router_bench_200_test.go ] || cp .github/bench1533/router_bench_200_test.go.txt $work/wt-$arm/router_bench_200_test.go
  (cd $work/wt-$arm && CGO_ENABLED=0 go test -c -o $work/bin/$arm.test . )
  echo "arm $arm ${sha[$arm]:0:8} patch ${patch[$arm]} router_tree.go $(sha256sum $work/wt-$arm/router_tree.go | cut -c1-12) binary $(sha256sum $work/bin/$arm.test | cut -c1-16)"
done
n=${#arms[@]}
for r in $(seq 1 $ROUNDS); do
  off=$(( (r - 1) % n ))
  for i in $(seq 0 $((n - 1))); do
    arm=${arms[$(( (off + i) % n ))]}
    $work/bin/$arm.test -test.run '^$' -test.bench "$BENCH" -test.benchtime 500ms -test.count 1 | grep -E '^Benchmark' | sed "s/^/r$r /" >> $work/out/$arm.txt
  done
  echo "round $r done $(date -u +%T)"
done
python3 - "$work/out" "${RUNNER_ARCH:-?}" "${arms[@]}" <<'EOF' | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
import sys, os, re, statistics as st
d, arch, arms = sys.argv[1], sys.argv[2], sys.argv[3:]
data = {}
for arm in arms:
    for line in open(os.path.join(d, arm + ".txt")):
        m = re.match(r"r\d+ (Benchmark\S+?)(-\d+)?\s+\d+\s+([\d.]+) ns/op", line)
        if m: data.setdefault(m.group(1), {}).setdefault(arm, []).append(float(m.group(3)))
cmax = max(abs(st.median(v["A2"]) / st.median(v["A"]) - 1) for v in data.values() if "A" in v and "A2" in v)
judged = [a for a in arms if a not in ("A2", "B", "C")]
print("## router lookups, hosted %s, arms %s: medians of %d rounds (ns/op), spread min-max" % (arch, " ".join(arms), min(len(x) for v in data.values() for x in v.values())))
print("Control C_max = largest |A2/A - 1| over all cases = %.2f %%. 'SLOWER' = slower than the baseline by more than C_max.\n" % (100 * cmax))
hdr = ["case"] + arms + ["A2/A"]
for a in judged: hdr += ["%s/B" % a, "%s/C" % a]
print("| " + " | ".join(hdr) + " |"); print("|" + "---|" * len(hdr))
fl = lambda r: ("SLOWER" if r > 1 else "faster") if abs(r - 1) > cmax else "inside"
count = {a: [0, 0] for a in judged}
for k in sorted(data):
    v = data[k]
    if not all(a in v for a in arms): continue
    md = {a: st.median(v[a]) for a in arms}
    row = [k.replace("Benchmark", "")] + ["%.2f (%.2f-%.2f)" % (md[a], min(v[a]), max(v[a])) for a in arms] + ["%.4f" % (md["A2"] / md["A"])]
    for a in judged:
        rb, rc = md[a] / md["B"], md[a] / md["C"]
        row += ["%.2f/%.2f=%.4f %s" % (md[a], md["B"], rb, fl(rb)), "%.2f/%.2f=%.4f %s" % (md[a], md["C"], rc, fl(rc))]
        count[a][0] += fl(rb) == "SLOWER"; count[a][1] += fl(rc) == "SLOWER"
    print("| " + " | ".join(row) + " |")
print()
for a in judged: print("arm %s: SLOWER than B in %d cases, SLOWER than C in %d cases (C_max %.2f %%)" % (a, count[a][0], count[a][1], 100 * cmax))
EOF
echo "raw lines per arm:"; wc -l $work/out/*.txt
for arm in "${arms[@]}"; do echo "== raw $arm"; cat $work/out/$arm.txt; done
