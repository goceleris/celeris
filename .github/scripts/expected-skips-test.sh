#!/usr/bin/env bash
# Self-test of expected-skips.sh on fixture lists and logs. Run from the
# repository root; the Lint job runs it, so a change to the checker that lets
# an unlisted skip through, or stops failing on a listed test that did not
# skip, is a red Lint and not a Drivers step that quietly passes.
#
# It also reads the real list, .github/expected-skips.txt: the list must be
# well-formed, and every job and step it names must have a step in
# .github/workflows/drivers.yml that calls the checker with that log, or its
# entries would never be read.
#
#   EXPECTED_SKIPS=path   the checker to test (default .github/scripts/expected-skips.sh)
set -euo pipefail

checker=${EXPECTED_SKIPS:-.github/scripts/expected-skips.sh}
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
fail=0

# check NAME JOB STEP LOG WANT_STATUS [WANT_STDERR_SUBSTRING]
check() {
  local name=$1 job=$2 step=$3 log=$4 want_status=$5 want_err=${6:-} status=0
  EXPECTED_SKIPS_FILE="$dir/list.txt" "$checker" "$job" "$step" "$log" >"$dir/out" 2>"$dir/err" || status=$?
  if [ "$status" -ne "$want_status" ]; then
    echo "FAIL $name: exit $status (want $want_status)"
    cat "$dir/out" "$dir/err"
    fail=1
    return
  fi
  if [ -n "$want_err" ] && ! grep -qF -e "$want_err" "$dir/err"; then
    echo "FAIL $name: stderr does not hold '$want_err':"
    cat "$dir/err"
    fail=1
    return
  fi
  echo "ok   $name"
}

cat >"$dir/list.txt" <<'EOF'
# a comment, then a blank line

job-a | step-1 | TestAlways | every | celeris#1 | skips on every run
job-a | step-1 | TestParent/sub/leaf | every | celeris#2 | a subtest that skips on every run
job-a | step-1 | TestSometimes | may | celeris#3 | skips on some servers only
job-b | step-1 | TestOther | every | celeris#4 | listed for another job only
EOF

# Every listed test of job-a step-1 as its log prints it, and a may entry that ran.
printf '%s\n' \
  '=== RUN   TestAlways' '    x_test.go:10: reason' '--- SKIP: TestAlways (0.00s)' \
  '=== RUN   TestParent' '=== RUN   TestParent/sub' '=== RUN   TestParent/sub/leaf' \
  '        --- SKIP: TestParent/sub/leaf (0.00s)' '    --- PASS: TestParent/sub (0.00s)' '--- PASS: TestParent (0.00s)' \
  '=== RUN   TestSometimes' '--- PASS: TestSometimes (0.01s)' \
  '=== RUN   TestRuns' '--- PASS: TestRuns (0.01s)' 'PASS' >"$dir/listed.log"
check "only listed tests skipped, every entry skipped: pass" job-a step-1 "$dir/listed.log" 0

# The same with the may entry skipped as well.
sed 's/^--- PASS: TestSometimes /--- SKIP: TestSometimes /' "$dir/listed.log" >"$dir/may-skipped.log"
check "a may entry that skipped: pass" job-a step-1 "$dir/may-skipped.log" 0

# DEMONSTRATION 1: a deliberate skip that the list does not name.
sed 's/^--- PASS: TestRuns /--- SKIP: TestRuns /' "$dir/listed.log" >"$dir/unlisted.log"
check "an unlisted skip fails" job-a step-1 "$dir/unlisted.log" 1 '--- SKIP: TestRuns'

# DEMONSTRATION 2: a deliberate listed every entry that did not skip (it passed).
sed 's/^--- SKIP: TestAlways /--- PASS: TestAlways /' "$dir/listed.log" >"$dir/not-skipped.log"
check "a listed every entry that passed fails" job-a step-1 "$dir/not-skipped.log" 1 'TestAlways'

# A listed every entry that failed, and one that is not in the log at all (renamed).
sed 's/^--- SKIP: TestAlways /--- FAIL: TestAlways /' "$dir/listed.log" >"$dir/failed.log"
check "a listed every entry that failed fails" job-a step-1 "$dir/failed.log" 1 'TestAlways'
grep -v 'TestAlways' "$dir/listed.log" >"$dir/renamed.log"
check "a listed every entry missing from the log fails" job-a step-1 "$dir/renamed.log" 1 'TestAlways'

# A subtest entry is literal: a skipped child of a listed subtest is not covered,
# and neither is its parent.
sed 's|^        --- SKIP: TestParent/sub/leaf |        --- SKIP: TestParent/sub/leaf/deeper |' "$dir/listed.log" >"$dir/child.log"
check "a child of a listed subtest is not covered" job-a step-1 "$dir/child.log" 1 'TestParent/sub/leaf/deeper'

# Entries apply to their own job and step only.
printf '%s\n' '=== RUN   TestX' '--- PASS: TestX (0.00s)' 'PASS' >"$dir/plain.log"
check "another job's entry does not cover a skip" job-b step-1 "$dir/listed.log" 1 '--- SKIP: TestAlways'
check "another step's entries are not required" job-a step-2 "$dir/plain.log" 0
check "a step with no entries fails on any skip" job-a step-2 "$dir/listed.log" 1 '--- SKIP: TestAlways'
check "job-b's every entry is required in job-b" job-b step-1 "$dir/plain.log" 1 'TestOther'

# skip-count.sh's own failure carries through: a SKIP line joined to output.
cp "$dir/listed.log" "$dir/joined.log"
printf 'x--- SKIP: TestAlways (0.00s)\n' >>"$dir/joined.log"
check "a joined SKIP line fails" job-a step-1 "$dir/joined.log" 1 'x--- SKIP: TestAlways'

# A malformed list fails every step that reads it, with exit 2.
cp "$dir/list.txt" "$dir/good.txt"
for bad in \
  'job-a | step-1 | TestFive | every | celeris#5' \
  'job-a | step-1 | TestBadWhen | always | celeris#5 | reason' \
  'job-a | step-1 |  | every | celeris#5 | reason' \
  'job-a | step-1 | TestAlways | every | celeris#1 | listed twice'; do
  { cat "$dir/good.txt"; printf '%s\n' "$bad"; } >"$dir/list.txt"
  check "a malformed list fails: $bad" job-a step-1 "$dir/listed.log" 2 'malformed'
done
cp "$dir/good.txt" "$dir/list.txt"

# The real list: well-formed, and every job and step it names is checked by a
# step of drivers.yml (job id from $GITHUB_JOB, step from the log name).
real=.github/expected-skips.txt
status=0
EXPECTED_SKIPS_FILE=$real "$checker" no-such-job no-such-step "$dir/plain.log" >"$dir/out" 2>"$dir/err" || status=$?
if [ "$status" -ne 0 ]; then
  echo "FAIL $real does not read as a valid list (exit $status):"
  cat "$dir/err"
  fail=1
else
  echo "ok   $real is well-formed"
fi
pairs=$(awk -F'|' '$0 !~ /^[[:space:]]*(#|$)/ { gsub(/[[:space:]]/, "", $1); gsub(/[[:space:]]/, "", $2); print $1 " " $2 }' "$real" | sort -u)
while read -r job step; do
  [ -n "$job" ] || continue
  # The job's block of drivers.yml, from "  <job>:" to the next job.
  block=$(awk -v j="  $job:" '$0 == j { on = 1; next } on && /^  [a-z][a-z0-9-]*:$/ { on = 0 } on' .github/workflows/drivers.yml)
  if printf '%s\n' "$block" | grep -qF -e "expected-skips.sh \"\$GITHUB_JOB\" $step $step.log"; then
    echo "ok   $real: $job $step is checked in drivers.yml"
  else
    echo "FAIL $real names job $job, step $step, and no step of that job in drivers.yml runs expected-skips.sh on $step.log"
    fail=1
  fi
done <<<"$pairs"

exit "$fail"
