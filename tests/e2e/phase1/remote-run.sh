#!/usr/bin/env bash
# Run a selected committed ref remotely; never exposes a host port.
set -Eeuo pipefail
cd "$(dirname "$0")/../../.."
. "${ZFRP_TEST_ENV:-deploy/test/.env}"
: "${ZFRP_TEST_HOST:?}" "${ZFRP_TEST_PORT:?}" "${ZFRP_TEST_USER:?}" "${ZFRP_TEST_KEY:?}" "${ZFRP_TEST_ROOT:?}"
[[ ${ZFRP_TEST_TASK:-} == t1 ]] || { echo 'ZFRP_TEST_TASK must be t1' >&2; exit 2; }
[[ $ZFRP_TEST_ROOT =~ ^/[A-Za-z0-9._/-]+$ ]] || exit 2
ref=${1:-HEAD}
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git archive "$ref" | COPYFILE_DISABLE=1 tar -xf - -C "$tmp"
mkdir -p "$tmp/tests/e2e/phase1"
cp -R tests/e2e/phase1/. "$tmp/tests/e2e/phase1/"
sshargs=(-i "$ZFRP_TEST_KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=30 -o ServerAliveCountMax=3 -p "$ZFRP_TEST_PORT")
# The remote side creates and owns a private temporary directory under the task root.
COPYFILE_DISABLE=1 tar -C "$tmp" -czf - . | ssh "${sshargs[@]}" "$ZFRP_TEST_USER@$ZFRP_TEST_HOST" \
  "set -eu; root='$ZFRP_TEST_ROOT'; test -f \"\$root/.zfrp-test-root\"; test ! -L \"\$root/.build.lock\"; d=\$(mktemp -d \"\$root/zfrp-t1-e2e.XXXXXXXX\"); trap 'rm -rf -- \"\$d\"' EXIT; tar -xzf - -C \"\$d\"; bash \"\$d/tests/e2e/phase1/server-run.sh\" \"\$root\" \"\$d\""
