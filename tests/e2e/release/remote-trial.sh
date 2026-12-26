#!/usr/bin/env bash
set -Eeuo pipefail
{
cd "$(dirname "$0")/../../.."
. "${ZFRP_TEST_ENV:-deploy/test/.env}"
: "${ZFRP_TEST_HOST:?}" "${ZFRP_TEST_PORT:?}" "${ZFRP_TEST_USER:?}" "${ZFRP_TEST_KEY:?}" "${ZFRP_TEST_ROOT:?}"
[[ $ZFRP_TEST_TASK == t3 && $ZFRP_TEST_ROOT =~ ^/[A-Za-z0-9._/-]+$ ]] || exit 2
ref=$(git rev-parse origin/main)
[[ $ref =~ ^[0-9a-f]{40}$ ]] || exit 2
timeout 2100 ssh -i "$ZFRP_TEST_KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=30 -o ServerAliveCountMax=3 -p "$ZFRP_TEST_PORT" "$ZFRP_TEST_USER@$ZFRP_TEST_HOST" "timeout 2000 bash -s -- '$ZFRP_TEST_ROOT' '$ref'" < tests/e2e/release/trial-server.sh
}
