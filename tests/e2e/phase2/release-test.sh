#!/usr/bin/env bash
set -Eeuo pipefail
root=$1 src=$2 run=$3
exec 7>>"$root/.zfrp-t2-suite.lock"
flock -w 10800 7
until (( $(awk '/^MemAvailable:/ {print $2}' /proc/meminfo) >= 2621440 )); do sleep 30; done
name="zfrp-t2-release-test-$run"
cleanup() {
 rc=$?; trap - EXIT HUP INT TERM
 owner=$(timeout 10 docker inspect -f '{{index .Config.Labels "zfrp.t2.release"}}' "$name" 2>/dev/null || true)
 if [[ $owner == "$run" ]]; then timeout 30 docker rm -f "$name" >/dev/null || rc=1; fi
 exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' HUP INT TERM
artifact="$root/zfrp-t2-artifacts-6155a87aa35b3f14860efb901425ae512103d4ad"
[[ $(cat "$artifact/COMPLETE") == 6155a87aa35b3f14860efb901425ae512103d4ad ]]
timeout --signal=TERM --kill-after=15s 1800s docker run --name "$name" --label "zfrp.t2.release=$run" \
  --cpus .75 --memory 1g --memory-swap 1g -v "$src:/work" -v "$artifact:/latest:ro" \
  python:3.13-alpine python -u /work/release-matrix.py
