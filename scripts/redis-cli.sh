#!/bin/sh
# redis-cli inside the Redis container, with REDIS_PASSWORD when there is one:
#   scripts/redis-cli.sh XLEN trade_decisions
tty=
if [ -t 0 ] && [ -t 1 ]; then tty=-it; fi
# shellcheck disable=SC2016,SC2086 # expanded inside the container / on purpose
exec docker exec $tty solana-redis sh -c \
  'if [ -n "$REDIS_PASSWORD" ]; then export REDISCLI_AUTH="$REDIS_PASSWORD"; fi; exec redis-cli "$@"' redis-cli "$@"
