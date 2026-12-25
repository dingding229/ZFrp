#!/usr/bin/env bash
set -Eeuo pipefail
root=$1
src=$2
cd "$src/tests/e2e/phase1"
export COMPOSE_PROJECT_NAME="zfrp-t1-$(basename "$src" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9' | tail -c 16)"
export E2E_IMAGE="$COMPOSE_PROJECT_NAME-panel:local"
export E2E_SETUP_TOKEN=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')
builder="$COMPOSE_PROJECT_NAME-builder"
D=(docker compose -f compose.yml)
child=''
run_bounded() {
  setsid timeout --signal=TERM --kill-after=10s "$@" &
  child=$!
  local rc=0
  wait "$child" || rc=$?
  child=''
  return "$rc"
}
interrupted() {
  trap '' HUP INT TERM
  if [[ -n $child ]]; then
    kill -TERM -- "-$child" 2>/dev/null || true
    for _ in {1..10}; do kill -0 "$child" 2>/dev/null || break; sleep 1; done
    kill -KILL -- "-$child" 2>/dev/null || true
    wait "$child" 2>/dev/null || true
    child=''
  fi
  exit 130
}
trap interrupted HUP INT TERM
cleanup() {
  local rc=$? failed=0
  trap - EXIT HUP INT TERM
  PROXY_IP=127.0.0.1 COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT_NAME}-proxy" timeout 60s docker compose -f proxy/compose.yml down --volumes --remove-orphans || failed=1
  timeout 60s "${D[@]}" down --volumes --remove-orphans || failed=1
  docker image rm "$E2E_IMAGE" >/dev/null 2>&1 || true
  docker buildx rm "$builder" >/dev/null 2>&1 || true
  for kind in container network volume; do
    if [[ $kind == container ]]; then
      found=$(docker ps -aq --filter "label=com.docker.compose.project=$COMPOSE_PROJECT_NAME") || failed=1
    else
      found=$(docker "$kind" ls -q --filter "label=com.docker.compose.project=$COMPOSE_PROJECT_NAME") || failed=1
    fi
    if [[ -n ${found:-} ]]; then echo "FAIL: $kind resources remain for $COMPOSE_PROJECT_NAME" >&2; failed=1; fi
  done
  if docker buildx inspect "$builder" >/dev/null 2>&1; then echo 'FAIL: builder remains' >&2; failed=1; fi
  ((failed == 0)) || rc=1
  exit "$rc"
}
trap cleanup EXIT
exec 9>>"$root/.build.lock"
deadline=$((SECONDS + 1800))
until flock -n 9; do
  if ((SECONDS >= deadline)); then echo 'FAIL: build lock wait exceeded 30 minutes' >&2; exit 124; fi
  echo 'Waiting for shared build lock (up to 30 minutes)...'
  sleep 60 & child=$!
  wait "$child" || true
  child=''
done
run_bounded 60s docker buildx create --name "$builder" --driver docker-container \
  --driver-opt memory=3g --driver-opt memory-swap=3g --driver-opt cpu-period=100000 --driver-opt cpu-quota=200000 >/dev/null
run_bounded 900s docker buildx build --builder "$builder" --load -t "$E2E_IMAGE" -f "$src/deploy/Dockerfile" "$src"
run_bounded 90s "${D[@]}" up -d panel
run_bounded 180s "${D[@]}" run --rm probe
# Recreate the volume before the negative run, so setup is repeatable.
run_bounded 60s "${D[@]}" down --volumes --remove-orphans
run_bounded 90s "${D[@]}" up -d panel
negative_log=$(mktemp)
if E2E_INVERT=1 run_bounded 180s "${D[@]}" run --rm probe >"$negative_log" 2>&1; then
  echo 'FAIL: inverted assertion unexpectedly passed' >&2
  exit 1
else
  if ! grep -q INVERTED_SETUP_ASSERTION "$negative_log"; then cat "$negative_log"; rm -f "$negative_log"; echo 'FAIL: negative run failed for another reason' >&2; exit 1; fi
  rm -f "$negative_log"
  echo 'PASS: inverted setup assertion failed as expected'
fi

run_bounded 600s bash proxy/run.sh
