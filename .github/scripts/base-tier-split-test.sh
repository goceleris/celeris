#!/usr/bin/env bash
# Self-test of base-tier-split.sh on fixture lists and logs (celeris#1605). Run from the
# repository root; the Lint job runs it, so a change to the guard that stops it failing on a
# test lost between the two halves, a test run twice, a test in the wrong half, a half that
# ran nothing or a missing log is a red Lint. No go command: the list of the tests comes from
# BASE_TIER_SPLIT_LIST.
#
#   BASE_TIER_SPLIT=path   the guard to test (default .github/scripts/base-tier-split.sh)
set -uo pipefail

guard=${BASE_TIER_SPLIT:-.github/scripts/base-tier-split.sh}
dir=$(mktemp -d)
trap 'rm -rf "$dir"' EXIT
fail=0
export BASE_TIER_SPLIT_LIST=$dir/list
run='Shutdown|Detach|SSE|Stream|WebSocket|Hijack|Drain'
half='Shutdown'

# The tests -list gives for $run, over two packages: the root package's and ./test/server's.
# TestShutdownTimeoutLateWrite and ...LateWriteRoutes are a prefix pair, TestMaxConnsHijack and
# TestMaxConnsHijackDroppedConnSlot another. BenchmarkShutdownX is listed and never run.
printf '%s\n' \
  TestShutdownTimeoutLateWrite TestShutdownTimeoutLateWriteRoutes TestDetachFlushes TestSSEKeepsOpen \
  TestMaxConnsHijack TestMaxConnsHijackDroppedConnSlot TestWebSocketEcho TestStreamWriterOverCap ExampleServer_Shutdown \
  BenchmarkShutdownLoop ok 'github.com/x/y 1.2s' >"$dir/list"

# runs NAME...: the `-v` lines of a log that ran those top-level tests (subtests and a PASS line included).
runs() {
  local t
  for t in "$@"; do
    printf '=== RUN   %s\n=== RUN   %s/sub\n--- PASS: %s/sub (0.00s)\n--- PASS: %s (0.01s)\n' "$t" "$t" "$t" "$t"
  done
  printf 'PASS\nok  \tgithub.com/x/y\t1.0s\n'
}
a_names=(TestShutdownTimeoutLateWrite TestShutdownTimeoutLateWriteRoutes ExampleServer_Shutdown)
b_names=(TestDetachFlushes TestSSEKeepsOpen TestMaxConnsHijack TestMaxConnsHijackDroppedConnSlot TestWebSocketEcho TestStreamWriterOverCap)

# expect NAME WANT_STATUS WANT_OUTPUT_SUBSTRING LOG_A LOG_B
expect() {
  local name=$1 want=$2 sub=$3 status=0
  "$guard" check "$run" "$half" "$4" "$5" >"$dir/out" 2>"$dir/err" || status=$?
  if [ "$status" -ne "$want" ]; then
    echo "FAIL $name: exit $status, want $want"; cat "$dir/out" "$dir/err"; fail=1
  elif [ -n "$sub" ] && ! grep -qF -e "$sub" "$dir/err" "$dir/out"; then
    echo "FAIL $name: output does not say '$sub':"; cat "$dir/out" "$dir/err"; fail=1
  else
    echo "ok   $name"
  fi
}
mk() { # mk FILE NAME... : write a log
  local f=$1
  shift
  runs "$@" >"$f"
}

mk "$dir/a" "${a_names[@]}"
mk "$dir/b" "${b_names[@]}"
expect "the halves are an exact complement" 0 "selects 9 tests; half A ran 3, half B ran 6" "$dir/a" "$dir/b"

# A test of the list in neither log (the -run of half B lost a word, or a test was dropped).
mk "$dir/b-lost" TestDetachFlushes TestSSEKeepsOpen TestMaxConnsHijack TestMaxConnsHijackDroppedConnSlot TestWebSocketEcho
expect "a test in neither half" 1 "expected and missing" "$dir/a" "$dir/b-lost"

# A test in both (the -skip of half B stopped working: a half A test ran again in B).
mk "$dir/b-twice" "${b_names[@]}" TestShutdownTimeoutLateWrite
expect "a half A test also ran in half B" 1 "ran and not expected here" "$dir/a" "$dir/b-twice"

# A test of half B in half A (the -run of half A is wider than the pattern).
mk "$dir/a-wide" "${a_names[@]}" TestDetachFlushes
expect "a half B test ran in half A" 1 "ran and not expected here" "$dir/a-wide" "$dir/b"

# A test that -run never selects ran (a pattern widened by a stray alternative).
mk "$dir/b-extra" "${b_names[@]}" TestUnrelated
expect "a test outside -run ran" 1 "TestUnrelated" "$dir/a" "$dir/b-extra"

# The same test twice in one log (-count=2 or a repeated package).
mk "$dir/a-dup" "${a_names[@]}" TestShutdownTimeoutLateWrite
expect "a test run twice in one half" 1 "ran and not expected here" "$dir/a-dup" "$dir/b"

# The prefix pair: dropping only the longer name must still be seen (names are compared whole).
mk "$dir/a-prefix" TestShutdownTimeoutLateWrite ExampleServer_Shutdown
expect "a prefix sibling missing" 1 "TestShutdownTimeoutLateWriteRoutes" "$dir/a-prefix" "$dir/b"

# A half that ran nothing (its step produced an empty log) and a log that is not there.
: >"$dir/empty"
expect "an empty half A log" 1 "expected and missing" "$dir/empty" "$dir/b"
expect "an empty half B log" 1 "expected and missing" "$dir/a" "$dir/empty"
expect "a missing half A log" 2 "cannot read" "$dir/nope" "$dir/b"

# Subtest lines and a test's own output must not count as top-level runs, and a joined line fails closed.
{ runs "${a_names[@]}"; printf 'x=== RUN   TestDetachFlushes\n'; } >"$dir/a-joined"
expect "a joined RUN line is not a run" 0 "" "$dir/a-joined" "$dir/b"
mk "$dir/b-joined" "${b_names[@]:1}"
printf 'output without newline=== RUN   TestDetachFlushes\n' >>"$dir/b-joined"
expect "a half B test whose RUN line is joined is missing" 1 "TestDetachFlushes" "$dir/a" "$dir/b-joined"

# A HALF that matches no test, or all of them, is not a split.
status=0
"$guard" check "$run" 'NoSuchWord' "$dir/a" "$dir/b" >"$dir/out" 2>"$dir/err" || status=$?
if [ "$status" -eq 1 ] && grep -q 'not a split' "$dir/err"; then echo "ok   a half that matches no test"; else echo "FAIL a half that matches no test: exit $status"; cat "$dir/err"; fail=1; fi
status=0
"$guard" check "$run" 'Test|Example' "$dir/a" "$dir/b" >"$dir/out" 2>"$dir/err" || status=$?
if [ "$status" -eq 1 ] && grep -q 'not a split' "$dir/err"; then echo "ok   a half that matches every test"; else echo "FAIL a half that matches every test: exit $status"; cat "$dir/err"; fail=1; fi

# A list without any test (a pattern that matches nothing passes both halves on "no tests to run").
printf 'ok\tgithub.com/x/y\t0.01s\n' >"$dir/list"
status=0
"$guard" check "$run" "$half" "$dir/a" "$dir/b" >"$dir/out" 2>"$dir/err" || status=$?
if [ "$status" -eq 1 ] && grep -q 'found no tests' "$dir/err"; then echo "ok   a list with no test"; else echo "FAIL a list with no test: exit $status"; cat "$dir/err"; fail=1; fi

# Usage.
status=0
"$guard" check "$run" "$half" "$dir/a" >/dev/null 2>&1 || status=$?
if [ "$status" -eq 2 ]; then echo "ok   usage"; else echo "FAIL usage: exit $status, want 2"; fail=1; fi

exit "$fail"
