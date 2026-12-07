#!/usr/bin/env bash
# pg-ceiling.sh IMAGE: the PostgreSQL pool at the server's connection limit (celeris#1585).
#
# Starts IMAGE (a postgres image) as the container pg-ceiling on
# 127.0.0.1:5433 with -c max_connections=20, the same users and scram auth as
# the conformance services, and runs the pgceiling tests of
# test/conformance/postgres against it. A service container cannot take
# server arguments, so the step starts its own. Every test named below must
# run once and pass (named-tally.sh); none may skip.
set -euo pipefail

[ "$#" -eq 1 ] || { echo "usage: pg-ceiling.sh IMAGE" >&2; exit 2; }
image=$1
here=$(cd "$(dirname "$0")" && pwd)

docker run -d --name pg-ceiling -p 127.0.0.1:5433:5432 \
  -e POSTGRES_USER=celeris -e POSTGRES_PASSWORD=celeris -e POSTGRES_DB=celeristest \
  -e POSTGRES_HOST_AUTH_METHOD=scram-sha-256 \
  -e POSTGRES_INITDB_ARGS="--auth-host=scram-sha-256 --auth-local=trust" \
  "$image" -c max_connections=20 >/dev/null

# The entrypoint's init server listens on the socket only; the TCP check
# passes once the final server is up.
ready=0
for _ in $(seq 1 60); do
  if docker exec pg-ceiling pg_isready -h 127.0.0.1 -U celeris -d celeristest >/dev/null 2>&1; then
    ready=1
    break
  fi
  sleep 1
done
if [ "$ready" != 1 ]; then
  echo "::error::pg-ceiling: the server did not become ready"
  docker logs pg-ceiling 2>&1 | tail -40
  exit 1
fi
docker exec pg-ceiling psql -U celeris -d celeristest -Atc 'SHOW max_connections'

log=${RUNNER_TEMP:-/tmp}/pg-ceiling.log
status=0
CELERIS_PG_CEILING_DSN='postgres://celeris:celeris@127.0.0.1:5433/celeristest?sslmode=disable' \
  go test -tags 'postgres pgceiling' -race -count=1 -timeout=300s -v \
  -run '^TestCeiling' ./test/conformance/postgres/ >"$log" 2>&1 || status=$?
cat "$log"
"$here"/named-tally.sh "pool at the server's connection limit" "$log" \
  TestCeilingFortyAgainstTwenty \
  TestCeilingGrowsWhenARoleLimitIsRaised \
  TestCeilingGrowsWhenAnotherClientLeaves \
  TestCeilingNothingObtainableReturnsTheError \
  TestCeilingContextEndsWhileWaiting \
  TestCeilingCloseReturnsErrPoolClosed || status=1
skipped=$("$here"/skip-count.sh "$log")
echo "pool at the server's connection limit: SKIP lines $skipped (want 0)"
[ "$skipped" -eq 0 ] || status=1
if [ "$status" -ne 0 ]; then
  echo "::error::pg-ceiling: the tests did not all run and pass"
  docker logs pg-ceiling 2>&1 | tail -60
fi
exit "$status"
