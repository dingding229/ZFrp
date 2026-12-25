#!/usr/bin/env bash
set -Eeuo pipefail
root=$1
src=$2
export E2E_SUITE=${3:-auth}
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
  COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT_NAME}-badhttps" timeout 60s docker compose -f proxy/bad-https.yml down --volumes --remove-orphans || failed=1
  PROXY_IP=127.0.0.1 COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT_NAME}-proxy" timeout 60s docker compose -f proxy/compose.yml down --volumes --remove-orphans || failed=1
  timeout 60s "${D[@]}" down --volumes --remove-orphans || failed=1
  docker image rm "$E2E_IMAGE" >/dev/null 2>&1 || true
  if docker image inspect "$E2E_IMAGE" >/dev/null 2>&1; then echo "FAIL: test image remains" >&2; failed=1; fi
  docker buildx rm "$builder" >/dev/null 2>&1 || true
  local stable=0 deadline=$((SECONDS + 90)) pass
  while ((SECONDS < deadline && stable < 5)); do
    pass=1
    for project in "$COMPOSE_PROJECT_NAME" "${COMPOSE_PROJECT_NAME}-proxy" "${COMPOSE_PROJECT_NAME}-badhttps"; do
      for kind in container network volume; do
        if [[ $kind == container ]]; then
          found=$(timeout 5s docker ps -aq --filter "label=com.docker.compose.project=$project") || pass=0
        else
          found=$(timeout 5s docker "$kind" ls -q --filter "label=com.docker.compose.project=$project") || pass=0
        fi
        [[ -z ${found:-} ]] || pass=0
      done
    done
    if ((pass)); then stable=$((stable + 1)); else stable=0; fi
    ((stable >= 5)) || sleep 2
  done
  if ((stable < 5)); then echo 'FAIL: project resource cleanup not confirmed' >&2; failed=1; fi
  if docker buildx inspect "$builder" >/dev/null 2>&1; then echo 'FAIL: builder remains' >&2; failed=1; fi
  if ((failed == 0)); then touch "$src/.cleanup-ok"; else rc=1; fi
  exit "$rc"
}
trap cleanup EXIT
# Match deploy/test: old root lock first, then shared host-wide lock.
locks=/run/lock/zfrp-test
mkdir -p -m 700 "$locks"
[[ -d $locks && ! -L $locks && -O $locks && ! -L $locks/build.lock ]] || { echo 'unsafe host lock' >&2; exit 1; }
exec 9>>"$root/.build.lock" 8>>"$locks/build.lock"
wait_lock() {
  local fd=$1 label=$2 deadline=$((SECONDS + 1800))
  until flock -n "$fd"; do
    if ((SECONDS >= deadline)); then echo "FAIL: $label lock wait exceeded 30 minutes" >&2; return 124; fi
    echo "Waiting for $label build lock (up to 30 minutes)..."
    sleep 60 & child=$!
    wait "$child" || true
    child=''
  done
}
wait_lock 9 root
wait_lock 8 host
run_bounded 60s docker buildx create --name "$builder" --driver docker-container \
  --driver-opt memory=3g --driver-opt memory-swap=3g --driver-opt cpu-period=100000 --driver-opt cpu-quota=200000 >/dev/null
run_bounded 900s docker buildx build --builder "$builder" --load -t "$E2E_IMAGE" -f "$src/deploy/Dockerfile" "$src"
run_bounded 90s "${D[@]}" up -d panel
run_bounded 480s "${D[@]}" run --rm probe
if [[ $E2E_SUITE == auth ]]; then
# Recreate the volume before the negative run, so setup is repeatable.
run_bounded 60s "${D[@]}" down --volumes --remove-orphans
run_bounded 90s "${D[@]}" up -d panel
negative_log="$src/negative.log"
if E2E_INVERT=1 run_bounded 180s "${D[@]}" run --rm probe >"$negative_log" 2>&1; then
  echo 'FAIL: inverted assertion unexpectedly passed' >&2
  exit 1
else
  if ! grep -q INVERTED_SETUP_ASSERTION "$negative_log"; then cat "$negative_log"; rm -f "$negative_log"; echo 'FAIL: negative run failed for another reason' >&2; exit 1; fi
  rm -f "$negative_log"
  echo 'PASS: inverted setup assertion failed as expected'
fi

run_bounded 180s bash proxy/bad-https.sh
run_bounded 600s bash proxy/run.sh
fi
