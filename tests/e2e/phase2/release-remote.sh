#!/usr/bin/env bash
set -Eeuo pipefail
cd "$(dirname "$0")/../../.."
. "${ZFRP_TEST_ENV:-deploy/test/.env}"
[[ $ZFRP_TEST_ROOT =~ ^/[A-Za-z0-9._/-]+$ ]] || exit 2
run=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
[[ $run =~ ^[0-9a-f]{32}$ ]] || exit 2
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
for ref in 5677ae4 d3f1553 b34185b; do
 mkdir "$tmp/$ref"
 git archive "$ref" | COPYFILE_DISABLE=1 tar -xf - -C "$tmp/$ref"
done
cp tests/e2e/phase2/release-build.sh tests/e2e/phase2/release-test.sh tests/e2e/phase2/release-matrix.py "$tmp/"
sshargs=(-i "$ZFRP_TEST_KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=30 -o ServerAliveCountMax=3 -p "$ZFRP_TEST_PORT")
COPYFILE_DISABLE=1 tar --no-xattrs --no-mac-metadata -C "$tmp" -czf - . | ssh "${sshargs[@]}" "$ZFRP_TEST_USER@$ZFRP_TEST_HOST" \
 "set -eu; root='$ZFRP_TEST_ROOT'; test -f \"\$root/.zfrp-test-root\"; d=\$(mktemp -d \"\$root/zfrp-t2-release.XXXXXXXX\"); trap 'rm -rf -- \"\$d\"' EXIT; tar -xzf - -C \"\$d\"; printf %s '$run' > \"\$d/.owner\"; bash \"\$d/release-build.sh\" \"\$root\" \"\$d\" '$run'; bash \"\$d/release-test.sh\" \"\$root\" \"\$d\" '$run'"
