#!/bin/bash
# inline-guard-884.sh: fails when the close-retire bookkeeping of the io_uring engine is no longer inlined (celeris#884, box 2).
# Why: at v1.5.11 the registration of a closed connection (noteClosedInflight) and the retirement of its stale CQE (noteStaleTerminalOp) were
# inlined; after celeris#813 neither was, and the close-retire path cost 5 to 11 % more (BenchmarkCloseRetireRecv and BenchmarkCloseRetireZCNotif).
# The fix splits them so that they are inlined again: noteStaleTerminalOp and retireStaleTerminalOp into staleConnCQE, and, on the two close paths
# (finishClose, finishCloseDetached), closedInflightIdle and noteClosedInflightIdle for a conn with no SEND_ZC and no held send completion.
# noteClosedInflightIdle sits at cost 76 of the compiler's 80: a small edit to it (or to encodeConnOpKey) turns it into a call again and no
# test fails. This guard reads the compiler's own -m output for linux/amd64 and linux/arm64 (cross-compiled, no cgo) and fails when a function
# below stopped being inlinable or when a call site below stopped being inlined. It matches function names, never line numbers or columns.
# usage: .github/scripts/inline-guard-884.sh      exit 0 when everything is inlined, 1 when something is not, 2 when the package does not build.
set -u
cd "$(dirname "$0")/../.." || exit 2
PKG=github.com/goceleris/celeris/internal/engine/iouring
DIR=./internal/engine/iouring
# "can inline <function as the compiler prints it>"
CAN=('(*Worker).noteClosedInflightIdle' '(*Worker).noteClosedInflight' 'closedInflightIdle' '(*Worker).noteStaleTerminalOp' '(*Worker).retireStaleTerminalOp')
# "<minimum number of inlined call sites> <function as the compiler prints it>": noteStaleTerminalOp and retireStaleTerminalOp are called once, in
# staleConnCQE; closedInflightIdle and noteClosedInflightIdle once each in finishClose and finishCloseDetached.
CALLS=('1 (*Worker).noteStaleTerminalOp' '1 (*Worker).retireStaleTerminalOp' '2 closedInflightIdle' '2 (*Worker).noteClosedInflightIdle')
bad=0
for arch in amd64 arm64; do
  out=$(GOOS=linux GOARCH=$arch CGO_ENABLED=0 go build -gcflags="$PKG=-m" -o /dev/null "$DIR" 2>&1) || {
    echo "inline-guard-884: go build $DIR for linux/$arch failed:"; printf '%s\n' "$out" | head -20; exit 2; }
  for fn in "${CAN[@]}"; do
    if printf '%s\n' "$out" | sed -n 's/^[^ ]* can inline \([^ ]*\).*/\1/p' | grep -q -x -F -- "$fn"; then
      echo "inline-guard-884: linux/$arch $fn is inlinable"
    else
      echo "inline-guard-884: FAIL linux/$arch $fn is NOT inlinable any more (celeris#884 box 2: the close-retire bookkeeping must stay inlined; see the header of .github/scripts/inline-guard-884.sh)"; bad=1
    fi
  done
  for spec in "${CALLS[@]}"; do
    min=${spec%% *}; fn=${spec#* }
    n=$(printf '%s\n' "$out" | grep -c -F -- "inlining call to $fn")
    if [ "$n" -ge "$min" ]; then
      echo "inline-guard-884: linux/$arch $fn is inlined at $n call site(s) (at least $min)"
    else
      echo "inline-guard-884: FAIL linux/$arch $fn is inlined at $n call site(s), at least $min expected (celeris#884 box 2: staleConnCQE, finishClose and finishCloseDetached must inline it)"; bad=1
    fi
  done
done
exit $bad
