#!/bin/bash
# inline-guard-test.sh: the guard passes on the real list and FAILS on a list naming a function that is not inlinable (SetHeader, which is too large by design).
set -u
cd "$(dirname "$0")/../.." || exit 2
.github/scripts/inline-guard.sh >/dev/null || { echo "inline-guard-test: the guard fails on the real list"; exit 1; }
tmp=$(mktemp); printf '. (*Context).SetHeader\n' > "$tmp"
if .github/scripts/inline-guard.sh "$tmp" >/dev/null; then echo "inline-guard-test: the guard did not fail on a non-inlinable function"; rm -f "$tmp"; exit 1; fi
rm -f "$tmp"; echo "inline-guard-test: ok"
