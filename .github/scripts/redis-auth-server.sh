#!/usr/bin/env bash
# redis-auth-server.sh IMAGE: start a Redis or Valkey server of IMAGE that
# requires a password AND has an ACL user, on 127.0.0.1:6380, for the
# redisspec authentication step of the Drivers workflow.
#
# The server's default user takes the password REDIS_AUTH_PASSWORD
# (--requirepass), and an ACL user `celeris` takes the same password with every
# key, channel and command (--user). The script returns only once:
#   - the default user answers PING with the password,
#   - the ACL user answers PING with its name and password, and ACL WHOAMI names it,
#   - a PING without a password is refused with NOAUTH,
# so the tests that follow run against a server that really requires one.
#
# IMAGE is redis:<version> or valkey/valkey:<version>-alpine; the container is
# named redis-auth. Exit status 0 ready, 1 not ready in 30 s, 2 usage.
set -euo pipefail

[ "$#" -eq 1 ] || { echo "usage: redis-auth-server.sh IMAGE" >&2; exit 2; }
image=$1
pw=${REDIS_AUTH_PASSWORD:?REDIS_AUTH_PASSWORD must be set}
case "$image" in
  valkey/*) server=valkey-server cli=valkey-cli ;;
  redis:*) server=redis-server cli=redis-cli ;;
  *) echo "redis-auth-server: $image is neither redis:<version> nor valkey/valkey:<tag>" >&2; exit 2 ;;
esac

docker run -d --name redis-auth -p 6380:6379 "$image" "$server" \
  --requirepass "$pw" \
  --user celeris on ">$pw" '~*' '&*' '+@all'

for _ in $(seq 1 30); do
  if [ "$(docker exec redis-auth "$cli" -a "$pw" --no-auth-warning ping 2>/dev/null || true)" = PONG ]; then
    echo "redis-auth ($image) answers PING as the default user with the password"
    who=$(docker exec redis-auth "$cli" --user celeris --pass "$pw" --no-auth-warning acl whoami 2>&1 || true)
    if [ "$who" != celeris ]; then
      echo "redis-auth: the ACL user celeris did not authenticate (ACL WHOAMI said: $who)"
      docker logs redis-auth || true
      exit 1
    fi
    echo "redis-auth: the ACL user celeris authenticates (ACL WHOAMI: $who)"
    if docker exec redis-auth "$cli" ping 2>&1 | grep -q NOAUTH; then
      echo "redis-auth refuses a PING without the password (NOAUTH)"
      exit 0
    fi
    echo "redis-auth answered a PING without the password: --requirepass did not take effect"
    exit 1
  fi
  sleep 1
done
docker logs redis-auth || true
echo "redis-auth did not answer PING within 30 s"
exit 1
