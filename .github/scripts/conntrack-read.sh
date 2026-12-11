#!/usr/bin/env bash
# conntrack-read.sh: one read-only line of the runner's connection-tracking and
# TCP retry counters at the end of a job that ran Go tests (celeris#1630).
#
# A full nf_conntrack table drops packets for every process on the runner, and
# a dropped SYN or segment on loopback is retried after 1, 2, 4 s: a test that
# opens tens of thousands of connections can make another test's write
# deadline seconds late. This line says how near each job came to the limit.
#
# It prints exactly one line, with a fixed prefix so a harvest of the job logs
# can find it:
#
#   CONNTRACK1630 job=J runner=OS/ARCH count=N max=N tablefull=N synretrans=N listenoverflows=N listendrops=N tcptimeouts=N
#
#   job         CONNTRACK_JOB, else GITHUB_JOB (the job key), then the job's
#               matrix values from CONNTRACK_MATRIX, with no spaces, e.g.
#               sweep-due[os:ubuntu-24.04-arm].
#   count, max  /proc/sys/net/netfilter/nf_conntrack_{count,max}: the entries
#               held at the end of the job and the table's size.
#   tablefull   lines of dmesg holding "nf_conntrack: table full" (the kernel
#               writes one per dropped packet, rate-limited).
#   synretrans, listenoverflows, listendrops, tcptimeouts
#               TcpExt TCPSynRetrans, ListenOverflows, ListenDrops and
#               TCPTimeouts from /proc/net/netstat: the absolute values that
#               `nstat -az` prints, counted since the runner booted.
#
# A hosted runner is a fresh machine for each job, so the counters cover this
# job alone. They are those of the runner's own network namespace, where the
# tests run; containers (the driver jobs' servers) keep their own.
#
# Anything unreadable prints n/a. The script never exits non-zero, and the
# workflow step that calls it also carries `continue-on-error: true`: it never
# changes a job's result. sudo (for dmesg, which Ubuntu restricts) is used only
# on a GitHub Actions runner, and with -n so that it can never prompt.
set -u

job=${CONNTRACK_JOB:-${GITHUB_JOB:-n/a}}
job=$(printf '%s' "$job" | tr -d '[:space:]')
[ -n "$job" ] || job=n/a
# CONNTRACK_MATRIX is toJSON(matrix): {"os": "ubuntu-latest"} becomes
# [os:ubuntu-latest]; a job without a matrix gets no suffix.
matrix=$(printf '%s' "${CONNTRACK_MATRIX:-}" | tr -d '[:space:]"{}')
case $matrix in
  '' | null) ;;
  *) job="${job}[${matrix}]" ;;
esac
runner="${RUNNER_OS:-$(uname -s 2>/dev/null || echo n/a)}/${RUNNER_ARCH:-$(uname -m 2>/dev/null || echo n/a)}"
runner=$(printf '%s' "$runner" | tr -d '[:space:]')

# readnum FILE: the file's first line if it is a number, else n/a.
readnum() {
  local v
  v=$(head -n 1 "$1" 2>/dev/null | tr -d '[:space:]')
  case $v in
    '' | *[!0-9]*) echo n/a ;;
    *) echo "$v" ;;
  esac
}

count=$(readnum /proc/sys/net/netfilter/nf_conntrack_count)
max=$(readnum /proc/sys/net/netfilter/nf_conntrack_max)

tablefull=n/a
if kmsg=$(dmesg 2>/dev/null); then
  tablefull=$(printf '%s\n' "$kmsg" | grep -c 'nf_conntrack: table full')
elif [ "${GITHUB_ACTIONS:-}" = true ] && kmsg=$(sudo -n dmesg 2>/dev/null); then
  tablefull=$(printf '%s\n' "$kmsg" | grep -c 'nf_conntrack: table full')
fi

# tcpext NAME: the TcpExt counter NAME from /proc/net/netstat, whose TcpExt
# section is a line of names followed by a line of values.
tcpext() {
  local v
  v=$(awk -v want="$1" '
    $1 == "TcpExt:" {
      if (!names) { for (i = 2; i <= NF; i++) col[$i] = i; names = 1; next }
      if (want in col) print $(col[want])
      exit
    }' /proc/net/netstat 2>/dev/null)
  case $v in
    '' | *[!0-9]*) echo n/a ;;
    *) echo "$v" ;;
  esac
}

echo "CONNTRACK1630 job=$job runner=$runner count=$count max=$max tablefull=$tablefull" \
  "synretrans=$(tcpext TCPSynRetrans) listenoverflows=$(tcpext ListenOverflows)" \
  "listendrops=$(tcpext ListenDrops) tcptimeouts=$(tcpext TCPTimeouts)"
exit 0
