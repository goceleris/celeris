#!/usr/bin/env bash
# base-tier-split.sh check RUN HALF LOG_A LOG_B: the guard of the two `go test` calls of the
# job iouring-base-tier's root step (celeris#1605, celeris#890).
#
# The step used to run `go test -run RUN . ./test/server` in one process per package and took
# 820 s, 655 s of it in ./test/server, against a -timeout of 820 s. -timeout is per test binary,
# so the step now makes two calls over the same packages:
#
#   half A   go test -run  HALF       . ./test/server      (the tests whose names match HALF)
#   half B   go test -run  RUN -skip HALF . ./test/server   (the tests RUN selects that HALF does not)
#
# `-run` and `-skip` apply the same regular expression to the top-level test name (a pattern
# without a slash never reaches subtests), so for a HALF that is one of the alternatives of RUN
# the two calls are an exact complement of the single call: a test is in A, or in B, never in
# both and never in neither. This script checks that from what ran, not from the flags:
#
#   1. R = the top-level names `go test -list RUN` gives for the two packages (`-list` ignores
#      -skip, so it gives the single call's set). A test that RUN selects at all must be in R.
#   2. The expected half A is the part of R whose names match HALF (grep -E, the same plain
#      alternation Go reads); the expected half B is the rest of R.
#   3. The top-level `=== RUN   Name` lines of LOG_A are exactly the expected half A, those of
#      LOG_B exactly the expected half B, each name once (a name that two packages define counts
#      twice in R, and must run twice). So no test of R is lost, none runs twice, none runs in
#      the wrong half, and nothing outside R ran.
#
# A -skip that stopped working (B would run half A's tests), a renamed or dropped -run word,
# a half whose log is empty or missing, a test in neither log: each is a red step.
#
#   BASE_TIER_SPLIT_LIST=file   take R from this file (one name per line) instead of running
#                               `go test -race -list` (the self-test uses it; no go needed)
#   BASE_TIER_SPLIT_PKGS        the packages (default ". ./test/server")
#
# Run it from the repository root. Exit status: 0 the split holds, 1 it does not, 2 usage or an
# unreadable log.
set -euo pipefail
export LC_ALL=C # sort and comm agree on one order

[ "${1:-}" = check ] && [ "$#" -eq 5 ] || { echo "usage: base-tier-split.sh check RUN HALF LOG_A LOG_B" >&2; exit 2; }
run=$2
half=$3
log_a=$4
log_b=$5
for f in "$log_a" "$log_b"; do
  [ -r "$f" ] || { echo "base-tier-split: cannot read $f (its step did not run?)" >&2; exit 2; }
done
[ -n "$run" ] && [ -n "$half" ] || { echo "base-tier-split: RUN and HALF must not be empty" >&2; exit 2; }

if [ -n "${BASE_TIER_SPLIT_LIST:-}" ]; then
  [ -r "$BASE_TIER_SPLIT_LIST" ] || { echo "base-tier-split: cannot read $BASE_TIER_SPLIT_LIST" >&2; exit 2; }
  listed=$(cat "$BASE_TIER_SPLIT_LIST")
else
  # shellcheck disable=SC2086  # the packages are word-split on purpose
  listed=$(go test -race -list "$run" ${BASE_TIER_SPLIT_PKGS:-. ./test/server})
fi
# Benchmarks are listed but never run here (no -bench); the Test, Example and Fuzz names are.
all=$(grep -E '^(Test|Example|Fuzz)' <<<"$listed" | sort || true)
if [ -z "$all" ]; then
  echo "base-tier-split: go test -list '$run' found no tests: a pattern that matches nothing would pass both halves" >&2
  exit 1
fi
want_a=$(grep -E "$half" <<<"$all" || true)
want_b=$(grep -vE "$half" <<<"$all" || true)
# A half with no test is a pattern that stopped matching (a renamed word): its call would pass on "no tests to run".
if [ -z "$want_a" ] || [ -z "$want_b" ]; then
  echo "base-tier-split: -list '$run' gives no test for half $([ -z "$want_a" ] && echo A || echo B) (HALF '$half'): the split is not a split" >&2
  exit 1
fi

# Top-level RUN lines only (a subtest's line has a slash). -a: a NUL byte in a log is text.
ran() { grep -aE '^=== RUN   [^/ ]+$' "$1" | sed -E 's/^=== RUN   //' | sort || true; }
got_a=$(ran "$log_a")
got_b=$(ran "$log_b")

bad=0
report() { # report WHAT WANT GOT: the names on one side only
  local only_want only_got
  only_want=$(comm -23 <(printf '%s\n' "$2") <(printf '%s\n' "$3") | grep . || true)
  only_got=$(comm -13 <(printf '%s\n' "$2") <(printf '%s\n' "$3") | grep . || true)
  echo "base-tier-split: $1 does not match what the single call would run:" >&2
  [ -z "$only_want" ] || echo "  expected and missing (or run in the other half): $(paste -sd' ' - <<<"$only_want")" >&2
  [ -z "$only_got" ] || echo "  ran and not expected here (twice, in the wrong half, or outside -run): $(paste -sd' ' - <<<"$only_got")" >&2
}
if [ "$want_a" != "$got_a" ]; then report "half A (-run '$half')" "$want_a" "$got_a"; bad=1; fi
if [ "$want_b" != "$got_b" ]; then report "half B (-run '$run' -skip '$half')" "$want_b" "$got_b"; bad=1; fi

na=$(grep -c . <<<"$got_a" || true)
nb=$(grep -c . <<<"$got_b" || true)
nr=$(grep -c . <<<"$all" || true)
echo "base-tier-split: -list '$run' selects $nr tests; half A ran $na, half B ran $nb (want $nr in all, each once, none in both)"
exit "$bad"
