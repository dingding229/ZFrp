#!/usr/bin/env bash
# Upload exactly the requested commit and build its immutable T2 artifacts.
set -Eeuo pipefail
cd "$(dirname "$0")/../../.."
. "${ZFRP_TEST_ENV:-deploy/test/.env}"
ZFRP_TEST_TASK=t2
[[ ${ZFRP_TEST_TASK:-} == t2 && $ZFRP_TEST_ROOT =~ ^/[A-Za-z0-9._/-]+$ ]] || exit 2
image_only=${ZFRP_T2_IMAGE_ONLY:-0}
[[ $image_only == 0 || $image_only == 1 ]] || exit 2
commit=$(git rev-parse "${1:-origin/main}^{commit}")
[[ $commit =~ ^[0-9a-f]{40}$ ]] || exit 2
sshargs=(-i "$ZFRP_TEST_KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=30 -o ServerAliveCountMax=3 -p "$ZFRP_TEST_PORT")
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git archive "$commit" | tar -xf - -C "$tmp"
mkdir -p "$tmp/tests/e2e/phase2"
cp tests/e2e/phase2/build-server.sh "$tmp/tests/e2e/phase2/"
COPYFILE_DISABLE=1 tar -C "$tmp" -czf - . | ssh "${sshargs[@]}" "$ZFRP_TEST_USER@$ZFRP_TEST_HOST" \
  "set -eu; root='$ZFRP_TEST_ROOT'; test -f \"\$root/.zfrp-test-root\"; d=\$(mktemp -d \"\$root/zfrp-t2-build.XXXXXXXX\"); trap 'rm -rf -- \"\$d\"' EXIT; tar -xzf - -C \"\$d\"; ZFRP_T2_IMAGE_ONLY='$image_only' bash \"\$d/tests/e2e/phase2/build-server.sh\" \"\$root\" \"\$d\" '$commit'"
