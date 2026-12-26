#!/usr/bin/env bash
set -Eeuo pipefail
cd "$(dirname "$0")/../../.."
. "${ZFRP_TEST_ENV:-deploy/test/.env}"
commit=$(git rev-parse "${1:-origin/main}^{commit}")
[[ $commit =~ ^[0-9a-f]{40}$ && $ZFRP_TEST_ROOT =~ ^/[A-Za-z0-9._/-]+$ ]] || exit 2
localdir=$(mktemp -d)
trap 'rm -rf "$localdir"' EXIT
git archive "$commit" | COPYFILE_DISABLE=1 tar -xf - -C "$localdir"
python3 tests/e2e/phase2/logs-instrument.py "$localdir"
sshargs=(-i "$ZFRP_TEST_KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=30 -o ServerAliveCountMax=3 -p "$ZFRP_TEST_PORT")
remote=$(cat <<'REMOTE'
set -Eeuo pipefail
root=$1 commit=$2
[[ -f $root/.zfrp-test-root && ! -L $root/.build.lock && ! -L $root/.zfrp-t2-suite.lock ]] || exit 2
dir=$(mktemp -d "$root/zfrp-t2-logdiag.XXXXXXXX")
out="$root/zfrp-t2-logdiag2-$commit"
name="zfrp-t2-logdiag2-build-${commit:0:12}"
cleanup() {
 rc=$?; trap - EXIT HUP INT TERM
 owner=$(timeout 10 docker inspect -f '{{index .Config.Labels "zfrp.t2.owner"}}' "$name" 2>/dev/null || true)
 if [[ $owner == "$commit" ]]; then timeout 30 docker rm -f "$name" >/dev/null || rc=1; fi
 rm -rf -- "$dir"
 if ((rc != 0)) && [[ -f $out/.zfrp-t2-owner && $(cat "$out/.zfrp-t2-owner") == "$commit" ]]; then rm -rf -- "$out"; fi
 exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM
[[ ! -e $out ]] || { echo 'diagnostic output already exists'; exit 1; }
mkdir -m 700 "$out"; echo "$commit" >"$out/.zfrp-t2-owner"
tar -xzf - -C "$dir"
exec 7>>"$root/.zfrp-t2-suite.lock" 9>>"$root/.build.lock" 8>>/run/lock/zfrp-test/build.lock
while :; do
  while ! flock -w 10800 9; do echo 'build lock wait expired; rejoining'; done
  while ! flock -w 10800 8; do echo 'host lock wait expired; rejoining'; done
  if flock -n 7; then break; fi
  flock -u 8; flock -u 9
  while ! flock -w 10800 7; do echo 'suite lock wait expired; rejoining'; done
  flock -u 7
done
timeout --signal=TERM --kill-after=15s 1800 docker run --name "$name" --label "zfrp.t2.owner=$commit" \
  --cpus 1.5 --memory 2g --memory-swap 2g -v "$dir:/src:ro" -v "$out:/out" -v zfrp-gocache:/cache \
  -w /src/backend -e GOCACHE=/cache/build -e GOMODCACHE=/cache/mod -e CGO_ENABLED=0 \
  golang:1.27-alpine go test -c -o /out/logs-diagnostic.test ./internal/app
echo "$commit" > "$out/COMPLETE"
echo "PASS: diagnostic test built from $commit"
REMOTE
)
payload=$(printf '%s' "$remote" | base64 | tr -d '\n')
COPYFILE_DISABLE=1 tar --no-xattrs --no-mac-metadata -C "$localdir" -czf - . | ssh "${sshargs[@]}" "$ZFRP_TEST_USER@$ZFRP_TEST_HOST" \
  "printf '%s' '$payload' | base64 -d > /tmp/zfrp-t2-logdiag-$$.sh; bash /tmp/zfrp-t2-logdiag-$$.sh '$ZFRP_TEST_ROOT' '$commit'; rc=\$?; rm -f /tmp/zfrp-t2-logdiag-$$.sh; exit \$rc"
