#!/usr/bin/env bash
set -Eeuo pipefail
root=$1 src=$2 run=$3
[[ -f $root/.zfrp-test-root && $run =~ ^[0-9a-f]{32}$ && ! -L $root/.build.lock && ! -L $root/.zfrp-t2-suite.lock ]] || exit 2
out="$src/out"; mkdir -m 700 "$out"
name="zfrp-t2-release-build-$run"
cleanup() {
  rc=$?; trap - EXIT HUP INT TERM
  owner=$(timeout 10s docker inspect -f '{{index .Config.Labels "zfrp.t2.release"}}' "$name" 2>/dev/null || true)
  if [[ $owner == "$run" ]]; then timeout 30s docker rm -f "$name" >/dev/null || rc=1; fi
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM
exec 7>>"$root/.zfrp-t2-suite.lock" 9>>"$root/.build.lock" 8>>/run/lock/zfrp-test/build.lock
while :; do
  while ! flock -w 10800 9; do echo 'root build lock timed out; requeue'; done
  while ! flock -w 10800 8; do echo 'host build lock timed out; requeue'; done
  if flock -n 7; then break; fi
  flock -u 8; flock -u 9
  while ! flock -w 10800 7; do echo 'suite lock timed out; requeue'; done
  flock -u 7
done
timeout --signal=TERM --kill-after=15s 1800s docker run --name "$name" --label "zfrp.t2.release=$run" \
 --cpus .75 --memory 1g --memory-swap 1g -v "$src:/src:ro" -v "$out:/out" -v zfrp-gocache:/cache \
 -e CGO_ENABLED=0 -e GOMAXPROCS=1 -e GOCACHE=/cache/build -e GOMODCACHE=/cache/mod golang:1.27-alpine sh -euc '
 for ref in 5677ae4 d3f1553 b34185b; do
   echo "building historical $ref"
   cd "/src/$ref/backend"
   go build -p=1 -o "/out/$ref" ./cmd/zfrp
 done
 '
flock -u 8; flock -u 9; flock -u 7
echo 'PASS: historical binaries compiled'
