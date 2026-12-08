#!/usr/bin/env bash
# Hosted arm64 router table, layout-neutral (bot msg_2874c03217e8). Throwaway branch, never merged.
# Arms: V = v1.5.11, V2 = v1.5.11 again (the control), and four link layouts each of
#   B = main before #1529 (1d4b7af1), M = main now, E = candidate E, F = candidate F.
# A layout is k = 1..4 tiny dead functions in aa_pad.go (sorted ahead of router_tree.go, reachable from an init so the linker
# keeps them). Go aligns arm64 functions to 16 bytes, so pads 1..4 step search through all four placements modulo 64
# (checked on a local build of main: pads 1, 2, 3 put it at 0, 16, 32). SPLIT=1 runs the 24 cases as two processes per observation. Each build prints
# where search starts. All 24 lookup cases, 12 interleaved rounds, the order shuffled per round, one process per observation.
set -euo pipefail
ROUNDS=${ROUNDS:-12}
declare -A base=([V]=1ff8feb48f3b7780ed3fb5bfb994cd587509b075 [B]=1d4b7af1573eea174b01f48f6c2c2624e54101aa
                 [M]=0b828e454f6e330e6829e5b9493eae83ee0e54f6 [E]=056892644773694435fbcea81193b561bd46c57e
                 [F]=b92909df97f2d5fcd5a384847886031f9f4c581b)
ARMS=(V V2); declare -A sha=([V]=${base[V]} [V2]=${base[V]}); declare -A pad=([V]=0 [V2]=0)
for t in B M E F; do for k in 1 2 3 4; do a=$t$k; ARMS+=($a); sha[$a]=${base[$t]}; pad[$a]=$k; done; done
if [ "${SPLIT:-0}" = 1 ]; then PATS=('^(BenchmarkRouterFind200|BenchmarkRD1533Small)$' '^(BenchmarkRouterFind|BenchmarkRouterFindStatic|BenchmarkRouterFindCatchAll|BenchmarkRouterFindManyRoutes)$')
else PATS=('^(BenchmarkRouterFind|BenchmarkRouterFindStatic|BenchmarkRouterFindCatchAll|BenchmarkRouterFind200|BenchmarkRouterFindManyRoutes|BenchmarkRD1533Small)$'); fi
work=$RUNNER_TEMP/arm; mkdir -p $work/bin $work/out
echo "runner: $(uname -srm), CPUs $(nproc), $(grep -m1 'model name' /proc/cpuinfo || true), $(go version)"
echo "cpu: implementer $(grep -m1 'CPU implementer' /proc/cpuinfo | awk -F: '{print $2}') part $(grep -m1 'CPU part' /proc/cpuinfo | awk -F: '{print $2}') variant $(grep -m1 'CPU variant' /proc/cpuinfo | awk -F: '{print $2}') split=${SPLIT:-0}"
git fetch -q origin $(printf '%s\n' "${base[@]}" | sort -u)
for arm in "${ARMS[@]}"; do
  git worktree add -q --detach $work/wt-$arm ${sha[$arm]}
  cp .github/bencharm2/zz_rd1533_small_bench_test.go.txt $work/wt-$arm/zz_rd1533_small_bench_test.go
  [ -f $work/wt-$arm/router_bench_200_test.go ] || cp .github/bencharm2/router_bench_200_test.go.txt $work/wt-$arm/router_bench_200_test.go
  k=${pad[$arm]}
  if [ "$k" -gt 0 ]; then
    {
      echo "package celeris"
      echo "// Dead padding for the layout-neutral table: never merged."
      printf 'var padKeep = []func() int{'; for i in $(seq 1 $k); do printf 'padF%d, ' $i; done; echo '}'
      echo 'var padSink int'
      echo 'func init() { for _, f := range padKeep { padSink += f() } }'
      for i in $(seq 1 $k); do echo "//go:noinline"; echo "func padF$i() int { return $i }"; done
    } > $work/wt-$arm/aa_pad.go
  fi
  (cd $work/wt-$arm && CGO_ENABLED=0 go test -c -o $work/bin/$arm.test . )
  start=$(go tool objdump -s '^github.com/goceleris/celeris\.search$' $work/bin/$arm.test | awk 'NR==2{print $2}')
  echo "arm $arm ${sha[$arm]:0:8} pad=$k search starts at $start mod64=$(( start % 64 ))"
done
for r in $(seq 1 $ROUNDS); do
  order=$(python3 -c "import random,sys; a=sys.argv[2:]; random.Random(int(sys.argv[1])).shuffle(a); print(' '.join(a))" $r "${ARMS[@]}")
  for arm in $order; do
    for pat in "${PATS[@]}"; do
      $work/bin/$arm.test -test.run '^$' -test.bench "$pat" -test.benchtime 500ms -test.count 1 | grep -E '^Benchmark' | sed "s/^/r$r /" >> $work/out/$arm.txt
    done
  done
  echo "round $r done $(date -u +%T)"
done
python3 - "$work/out" "${ARMS[*]}" <<'EOF' | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
import sys, os, re, statistics as st
d = sys.argv[1]; arms = sys.argv[2].split(); data = {}
for arm in arms:
    for line in open(os.path.join(d, arm + ".txt")):
        m = re.match(r"r\d+ (Benchmark\S+?)(-\d+)?\s+\d+\s+([\d.]+) ns/op", line)
        if m: data.setdefault(m.group(1).replace("Benchmark", ""), {}).setdefault(arm, []).append(float(m.group(3)))
cases = sorted(k for k, v in data.items() if all(a in v for a in arms))
med = {k: {a: st.median(data[k][a]) for a in arms} for k in cases}
cmax = max(abs(med[k]["V2"] / med[k]["V"] - 1) for k in cases)
print("## arm64 router table, layout-neutral: control C_max = |V2/V - 1| = %.2f %%" % (100 * cmax))
print("Per tree: fastest / median / slowest of its four layouts (ns/op); v1.5.11 is the median of V and V2.\n")
print("| case | v1.5.11 | before #1529 (min/med/max) | main | E | F |")
print("|---|---|---|---|---|---|")
for k in cases:
    v = st.median([med[k]["V"], med[k]["V2"]])
    cells = []
    for t in "BMEF":
        xs = sorted(med[k][t + str(i)] for i in range(1, 5))
        cells.append("%.1f / %.1f / %.1f" % (xs[0], st.median(xs), xs[-1]))
    print("| %s | %.1f | %s |" % (k, v, " | ".join(cells)))
print("\nRAW-MEDIANS " + repr(med))
EOF
