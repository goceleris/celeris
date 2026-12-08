#!/bin/bash
# inline-guard.sh [LIST]: fails when a function that a review relied on being inlinable no longer is.
# Why: some request-path functions sit close to the compiler's inlining budget (80): SetHeaderTrust is at cost 79. A change that pushes one over
# turns every caller's inlined copy into a call, and no test fails (it shows up much later as a cost in a benchmark). LIST (default
# .github/inline-guard.list) has one entry per line: `<package directory> <function as the compiler prints it>`; `#` lines are comments.
set -u
cd "$(dirname "$0")/../.." || exit 2
LIST=${1:-.github/inline-guard.list}
[ -r "$LIST" ] || { echo "inline-guard: list $LIST not found or not readable"; exit 2; }
bad=0
dirs=$(grep -v -E '^\s*(#|$)' "$LIST" | awk '{print $1}' | sort -u)
[ -n "$dirs" ] || { echo "inline-guard: list $LIST names no function"; exit 2; }
for d in $dirs; do
  out=$(go build -gcflags='-m=2' "./$d" 2>&1) || { echo "inline-guard: go build ./$d failed:"; echo "$out" | head -20; exit 2; }
  while read -r dir fn; do
    [ "$dir" = "$d" ] || continue
    line=$(printf '%s\n' "$out" | grep -F -- "can inline $fn with cost " | head -1)
    if [ -n "$line" ]; then
      echo "inline-guard: ./$d $fn is inlinable ($(printf '%s' "$line" | sed -E 's/.*with cost ([0-9]+).*/cost \1/') of 80)"
    else
      why=$(printf '%s\n' "$out" | grep -F -- "cannot inline $fn" | head -1)
      echo "inline-guard: FAIL ./$d $fn is NOT inlinable any more: ${why:-no 'can inline' line}"; bad=1
    fi
  done < <(grep -v -E '^\s*(#|$)' "$LIST")
done
exit $bad
