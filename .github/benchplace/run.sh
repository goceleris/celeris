#!/usr/bin/env bash
# Hosted placement experiment (bot msg_dbfe2050bdae): is the amd64 router lookup's speed set by WHERE the linker places it?
# Arms: V = v1.5.11, V2 = v1.5.11 built again (the control), M = main now, P1..P4 = main now plus ONLY dead padding code:
# a file aa_pad.go (sorted ahead of router_tree.go) with k tiny functions kept reachable by a package variable. Go aligns functions
# to 32 bytes on amd64, so each added function moves everything after it, search included, by 32 bytes: search's start
# alternates between 0 and 32 modulo 64. The script PRINTS search's start address in every arm, so the shift is read, not assumed.
# Same cases, rounds and benchtime as the sweep (run 47954762033). Throwaway branch, never merged.
set -euo pipefail
ROUNDS=${ROUNDS:-12}
declare -a ARMS=(V V2 M P1 P2 P3 P4)
V=1ff8feb48f3b7780ed3fb5bfb994cd587509b075
M=0b828e454f6e330e6829e5b9493eae83ee0e54f6
declare -A sha=([V]=$V [V2]=$V [M]=$M [P1]=$M [P2]=$M [P3]=$M [P4]=$M)
declare -A pad=([V]=0 [V2]=0 [M]=0 [P1]=1 [P2]=2 [P3]=3 [P4]=4)
BENCH='^(BenchmarkRouterFind200|BenchmarkRD1533Small)$/^(catchall_hit|miss_deep|miss_prefix_shared|miss_unknown_prefix|param_hit_admin|param_hit_nested|users_se|static_hit|miss_other_first_byte)$'
BENCH2='^(BenchmarkRouterFindCatchAll|BenchmarkRouterFindManyRoutes)$'
work=$RUNNER_TEMP/place; mkdir -p $work/bin $work/out
echo "runner: $(uname -srm), CPUs $(nproc), $(grep -m1 'model name' /proc/cpuinfo || true), $(go version)"
git fetch -q origin $V $M
for arm in "${ARMS[@]}"; do
  git worktree add -q --detach $work/wt-$arm ${sha[$arm]}
  cp .github/benchplace/zz_rd1533_small_bench_test.go.txt $work/wt-$arm/zz_rd1533_small_bench_test.go
  [ -f $work/wt-$arm/router_bench_200_test.go ] || cp .github/benchplace/router_bench_200_test.go.txt $work/wt-$arm/router_bench_200_test.go
  k=${pad[$arm]}
  if [ "$k" -gt 0 ]; then
    {
      echo "package celeris"
      echo "// Dead padding for the placement experiment: never called, kept by padKeep. Never merged."
      printf 'var padKeep = []func() int{'; for i in $(seq 1 $k); do printf 'padF%d, ' $i; done; echo '}'
      # Reachable from an init, or the linker drops the padding as dead code (run 47959228111: search did not move).
      echo 'var padSink int'
      echo 'func init() { for _, f := range padKeep { padSink += f() } }'
      for i in $(seq 1 $k); do echo "//go:noinline"; echo "func padF$i() int { return $i }"; done
    } > $work/wt-$arm/aa_pad.go
  fi
  (cd $work/wt-$arm && CGO_ENABLED=0 go test -c -o $work/bin/$arm.test . )
  start=$(go tool objdump -s '^github.com/goceleris/celeris\.search$' $work/bin/$arm.test | awk 'NR==2{print $2}')
  echo "arm $arm ${sha[$arm]:0:8} pad=$k search starts at $start mod64=$(( start % 64 )) binary $(sha256sum $work/bin/$arm.test | cut -c1-16)"
done
for r in $(seq 1 $ROUNDS); do
  order=$(python3 -c "import random,sys; a=sys.argv[2:]; random.Random(int(sys.argv[1])).shuffle(a); print(' '.join(a))" $r "${ARMS[@]}")
  for arm in $order; do
    for pat in "$BENCH" "$BENCH2"; do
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
print("## placement experiment: medians (ns/op), ratio to v1.5.11; control C_max = |V2/V - 1| = %.2f %%" % (100 * cmax))
print("M = main now; P1..P4 = main now plus k dead padding functions ahead of the router (see the 'search starts at' lines).\n")
print("| case | M | P1 | P2 | P3 | P4 | max/min over M,P1..P4 |")
print("|---|---|---|---|---|---|---|")
for k in cases:
    xs = [med[k][a] for a in ("M", "P1", "P2", "P3", "P4")]
    print("| %s | %s | %.3f |" % (k, " | ".join("%.1f (%.3f)" % (x, x / med[k]["V"]) for x in xs), max(xs) / min(xs)))
print("\nRAW-MEDIANS " + repr(med))
EOF
