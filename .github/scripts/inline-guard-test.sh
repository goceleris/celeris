#!/bin/bash
# inline-guard-test.sh: the guard passes on the real list; exits 1 with "NOT inlinable" on a list naming a function that is not inlinable (SetHeader, which is too large by design);
# and exits 2 (not 0) on a missing list and on a list that names no function.
set -u
cd "$(dirname "$0")/../.." || exit 2
.github/scripts/inline-guard.sh >/dev/null || { echo "inline-guard-test: the guard fails on the real list"; exit 1; }
tmp=$(mktemp); printf '. (*Context).SetHeader\n' > "$tmp"
out=$(.github/scripts/inline-guard.sh "$tmp"); rc=$?
rm -f "$tmp"
[ "$rc" -eq 1 ] || { echo "inline-guard-test: a non-inlinable function exited $rc, want 1"; exit 1; }
case "$out" in *"NOT inlinable"*) ;; *) echo "inline-guard-test: no 'NOT inlinable' line for a non-inlinable function"; exit 1;; esac
.github/scripts/inline-guard.sh /nonexistent/inline-guard.list >/dev/null 2>&1; rc=$?
[ "$rc" -eq 2 ] || { echo "inline-guard-test: a missing list exited $rc, want 2"; exit 1; }
tmp=$(mktemp); printf '# comments only\n' > "$tmp"
.github/scripts/inline-guard.sh "$tmp" >/dev/null 2>&1; rc=$?
rm -f "$tmp"
[ "$rc" -eq 2 ] || { echo "inline-guard-test: an empty list exited $rc, want 2"; exit 1; }
echo "inline-guard-test: ok"
