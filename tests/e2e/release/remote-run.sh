#!/usr/bin/env bash
# T3 isolated runner; credentials are read only from the ignored local environment.
set -Eeuo pipefail
cd "$(dirname "$0")/../../.."
. "${ZFRP_TEST_ENV:-deploy/test/.env}"
: "${ZFRP_TEST_HOST:?}" "${ZFRP_TEST_PORT:?}" "${ZFRP_TEST_USER:?}" "${ZFRP_TEST_KEY:?}" "${ZFRP_TEST_ROOT:?}"
[[ $ZFRP_TEST_TASK == t3 && $ZFRP_TEST_ROOT =~ ^/[A-Za-z0-9._/-]+$ ]] || exit 2
case ${1:-} in install|status|setup|security|clean) ;; *) echo 'usage: remote-run.sh install|status|setup|security|clean' >&2; exit 2;; esac
commit=$(git rev-parse HEAD)
[[ $commit =~ ^[a-f0-9]{40}$ ]] || exit 2
timeout 2100 ssh -i "$ZFRP_TEST_KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=30 -o ServerAliveCountMax=3 -p "$ZFRP_TEST_PORT" "$ZFRP_TEST_USER@$ZFRP_TEST_HOST" \
  "timeout 2000 bash -s -- '$ZFRP_TEST_ROOT' '$1' '$commit'" < tests/e2e/release/server-run.sh
