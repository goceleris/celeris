#!/usr/bin/env bash
# Hosted router sweep (bot msg_dc472958d050): every squash on main that touched router.go or router_tree.go since v1.5.11,
# measured interleaved against v1.5.11 and a second build of v1.5.11 (the control). Throwaway branch, never merged.
# Arms: V = v1.5.11, V2 = v1.5.11 built again from its own worktree (control), S01..S10 = main right after each router squash, M = main now.
# One process per observation, -test.benchtime 500ms, the arm order shuffled per round with a fixed seed. Only the cases that were
# slower than v1.5.11 on the cluster (plus static_hit as an unaffected case).
set -euo pipefail
ROUNDS=${ROUNDS:-12}
declare -a ARMS=(V V2 S01 S02 S03 S04 S05 S06 S07 S08 S09 S10 M)
declare -A sha=(
  [V]=1ff8feb48f3b7780ed3fb5bfb994cd587509b075 [V2]=1ff8feb48f3b7780ed3fb5bfb994cd587509b075
  [S01]=93e5b76cfcbae1d1b2ebf3050eba6879edf8f9c2 [S02]=fa76fe65f6d97dcd3f8e6088148d823747332207
  [S03]=df31adc44ade2dde8b26284ba26ecc2b641ecb8d [S04]=df8df75be4137202eca413b37142371e87dc3e6c
  [S05]=b155073b3c045cbc5d3b89545ce6cfbc99c3f7ac [S06]=023d688b024527bc5f18f5743126fe0f2f086ee9
  [S07]=17178aa20d7aed5ff3b7d89b61dcb2cfcfddebb2 [S08]=c8480434cb530ccdad9a65d868b3c3c3be40c91f
  [S09]=1aed38fac450d1bfa91733b94935f569f22bf7db [S10]=be66c140e655065934a04747d72957d1791dafaf
  [M]=0b828e454f6e330e6829e5b9493eae83ee0e54f6 )
# Two patterns: a two-level pattern skips the benchmarks that have no sub-benchmarks.
BENCH='^(BenchmarkRouterFind200|BenchmarkRD1533Small)$/^(catchall_hit|miss_deep|miss_prefix_shared|miss_unknown_prefix|param_hit_admin|param_hit_nested|users_se|static_hit|miss_other_first_byte)$'
BENCH2='^(BenchmarkRouterFindCatchAll|BenchmarkRouterFindManyRoutes)$'
root=$(pwd); work=$RUNNER_TEMP/sweep; mkdir -p $work/bin $work/out
echo "runner: $(uname -srm), CPUs $(nproc), $(grep -m1 'model name' /proc/cpuinfo || true), $(go version)"
echo "governor: $(cat /sys/devices/system/cpu/cpu0/cpufreq/scaling_governor 2>/dev/null || echo n/a)"
git fetch -q origin $(printf '%s\n' "${sha[@]}" | sort -u)
built=()
for arm in "${ARMS[@]}"; do
  git worktree add -q --detach $work/wt-$arm ${sha[$arm]}
  cp .github/benchsweep/zz_rd1533_small_bench_test.go.txt $work/wt-$arm/zz_rd1533_small_bench_test.go
  [ -f $work/wt-$arm/router_bench_200_test.go ] || cp .github/benchsweep/router_bench_200_test.go.txt $work/wt-$arm/router_bench_200_test.go
  if (cd $work/wt-$arm && CGO_ENABLED=0 go test -c -o $work/bin/$arm.test . ) > $work/build-$arm.log 2>&1; then
    built+=($arm); echo "arm $arm ${sha[$arm]:0:8} binary $(sha256sum $work/bin/$arm.test | cut -c1-16)"
  else
    echo "arm $arm ${sha[$arm]:0:8} DID NOT BUILD:"; tail -5 $work/build-$arm.log
  fi
done
for r in $(seq 1 $ROUNDS); do
  order=$(python3 -c "import random,sys; a=sys.argv[2:]; random.Random(int(sys.argv[1])).shuffle(a); print(' '.join(a))" $r "${built[@]}")
  for arm in $order; do
    for pat in "$BENCH" "$BENCH2"; do
      $work/bin/$arm.test -test.run '^$' -test.bench "$pat" -test.benchtime 500ms -test.count 1 | grep -E '^Benchmark' | sed "s/^/r$r /" >> $work/out/$arm.txt
    done
  done
  echo "round $r done $(date -u +%T)"
done
python3 - "$work/out" "${built[*]}" <<'EOF' | tee -a "${GITHUB_STEP_SUMMARY:-/dev/null}"
import sys, os, re, statistics as st
d = sys.argv[1]; arms = sys.argv[2].split(); data = {}
for arm in arms:
    for line in open(os.path.join(d, arm + ".txt")):
        m = re.match(r"r\d+ (Benchmark\S+?)(-\d+)?\s+\d+\s+([\d.]+) ns/op", line)
        if m: data.setdefault(m.group(1).replace("Benchmark", ""), {}).setdefault(arm, []).append(float(m.group(3)))
cases = sorted(k for k, v in data.items() if all(a in v for a in arms))
med = {k: {a: st.median(data[k][a]) for a in arms} for k in cases}
cmax = max(abs(med[k]["V2"] / med[k]["V"] - 1) for k in cases)
print("## router sweep since v1.5.11: medians (ns/op) of %d rounds; control C_max = largest |V2/V - 1| = %.2f %%" % (min(len(data[k][a]) for k in cases for a in arms), 100 * cmax))
print("Each arm is main right after that squash. 'x/V' against v1.5.11; 'step' against the previous arm; a step beyond C_max is marked * (slower) or - (faster).\n")
seq = [a for a in arms if a not in ("V2",)]
print("| case | " + " | ".join(seq) + " |")
print("|---|" + "---|" * len(seq))
for k in cases:
    cells = []
    prev = None
    for a in seq:
        x = med[k][a] / med[k]["V"]
        mark = ""
        if prev is not None:
            step = med[k][a] / med[k][prev]
            if abs(step - 1) > cmax: mark = "*" if step > 1 else "-"
        cells.append("%.1f %.3f%s" % (med[k][a], x, mark))
        prev = a
    print("| %s | %s |" % (k, " | ".join(cells)))
print("\nRAW-MEDIANS " + repr({k: med[k] for k in cases}))
EOF
echo "raw lines per arm:"; wc -l $work/out/*.txt
