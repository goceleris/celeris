#!/usr/bin/env bash
# expected-skips.sh JOB STEP LOG: judge the `--- SKIP` lines of a `go test -v`
# log against the EXPECTED SKIPS list, .github/expected-skips.txt.
#
# JOB is the job id of the workflow (drivers.yml passes $GITHUB_JOB), STEP the
# step's log name without `.log`. Only the entries of that job and step apply.
# Three checks, each failing the step:
#
#   1. Every SKIP line is counted by skip-count.sh, which also fails on a SKIP
#      line that output without a trailing newline joined to another line.
#   2. Every test that skipped is listed for this job and step, by its full
#      name (a subtest included); a name is literal and covers nothing below it.
#   3. Every entry marked `every` skipped: a listed test that passed, failed,
#      or is not in the log at all (renamed or removed) fails, so the list
#      cannot go stale. An entry marked `may` may skip or run.
#
# The whole list is checked for its format on every call (six fields
# separated by `|`, `when` is every or may, no entry twice), so a broken line
# anywhere fails every step that reads it.
#
#   EXPECTED_SKIPS_FILE=path   the list to read (default .github/expected-skips.txt
#                              next to this script's directory; the self-test
#                              points it at fixtures)
#
# Prints one summary line on stdout, and the offending names with what to do
# on stderr. Exit status 0 all hold, 1 some do not, 2 usage, an unreadable
# file, or a malformed list.
set -euo pipefail

[ "$#" -eq 3 ] || { echo "usage: expected-skips.sh JOB STEP LOG" >&2; exit 2; }
job=$1
step=$2
log=$3
here=$(cd "$(dirname "$0")" && pwd)
list=${EXPECTED_SKIPS_FILE:-$here/../expected-skips.txt}
[ -r "$log" ] || { echo "expected-skips: cannot read $log" >&2; exit 2; }
[ -r "$list" ] || { echo "expected-skips: cannot read $list" >&2; exit 2; }
[ -n "$job" ] && [ -n "$step" ] || { echo "expected-skips: JOB and STEP must not be empty" >&2; exit 2; }

fail=0
skipped=$("$here"/skip-count.sh "$log") || fail=1
skipped=${skipped:-?}

# One tagged line per finding: BAD (the list's format), UNLISTED (a skip the
# list does not name for this step), NOTSKIPPED (an `every` entry that did not
# skip), then COUNTS. Tags go to stdout and are sorted out below, which keeps
# the awk portable (no /dev/stderr).
result=$(awk -v job="$job" -v step="$step" -v listname="$list" '
  BEGIN { FS = "|"; nlisted = 0; nevery = 0 }
  FNR == NR {
    if ($0 ~ /^[[:space:]]*(#|$)/) next
    if (NF != 6) { printf "BAD %s:%d: want 6 fields separated by |, got %d\n", listname, FNR, NF; next }
    for (i = 1; i <= 6; i++) {
      gsub(/^[[:space:]]+|[[:space:]]+$/, "", $i)
      if ($i == "") { printf "BAD %s:%d: field %d is empty\n", listname, FNR, i; next }
    }
    if ($4 != "every" && $4 != "may") { printf "BAD %s:%d: when is \"%s\", want every or may\n", listname, FNR, $4; next }
    if ($3 ~ /[[:space:]]/) { printf "BAD %s:%d: the test name \"%s\" holds a space\n", listname, FNR, $3; next }
    key = $1 SUBSEP $2 SUBSEP $3
    if (key in seen) { printf "BAD %s:%d: %s %s %s is listed twice\n", listname, FNR, $1, $2, $3; next }
    seen[key] = 1
    if ($1 == job && $2 == step) {
      when[$3] = $4
      order[++nlisted] = $3
      if ($4 == "every") nevery++
    }
    next
  }
  /^[[:space:]]*--- SKIP: / {
    split($0, f, " ")
    name = f[3]
    did[name] = 1
    if (!(name in when)) print "UNLISTED " $0
  }
  END {
    nnot = 0
    for (i = 1; i <= nlisted; i++) {
      n = order[i]
      if (when[n] == "every" && !(n in did)) { print "NOTSKIPPED " n; nnot++ }
    }
    printf "COUNTS %d %d\n", nlisted, nevery
  }
' "$list" "$log")

bad=$(printf '%s\n' "$result" | sed -n 's/^BAD //p')
unlisted=$(printf '%s\n' "$result" | sed -n 's/^UNLISTED //p')
notskipped=$(printf '%s\n' "$result" | sed -n 's/^NOTSKIPPED //p')
counts=$(printf '%s\n' "$result" | sed -n 's/^COUNTS //p')
nlisted=${counts%% *}
nevery=${counts##* }

if [ -n "$bad" ]; then
  printf '%s\n' "$bad" >&2
  echo "expected-skips: $list is malformed (see its header for the format)" >&2
  exit 2
fi

count() { if [ -z "$1" ]; then echo 0; else printf '%s\n' "$1" | wc -l | tr -d '[:space:]'; fi; }
n_unlisted=$(count "$unlisted")
n_not=$(count "$notskipped")

echo "expected-skips $job $step: SKIP lines $skipped, listed for this step $nlisted ($nevery every), skipped but not listed $n_unlisted (want 0), listed every but did not skip $n_not (want 0)"
if [ "$n_unlisted" -ne 0 ]; then
  fail=1
  printf '%s\n' "$unlisted" >&2
  echo "expected-skips: these tests skipped and $list does not list them for job $job, step $step." >&2
  echo "A skip is not coverage: make the test run here, or list it with the reason and what runs it instead." >&2
fi
if [ "$n_not" -ne 0 ]; then
  fail=1
  printf '%s\n' "$notskipped" >&2
  echo "expected-skips: these tests are listed as skipping on every run of job $job, step $step, and did not skip" >&2
  echo "(they passed, failed, or are not in the log: renamed or removed). Remove or correct their entries in $list." >&2
fi
exit "$fail"
