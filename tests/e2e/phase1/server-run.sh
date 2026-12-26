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
  # Enumerate only this invocation's projects and recheck each object's label
  # immediately before removing by ID. Never invoke a global prune.
  local project kind id label
  for project in "$COMPOSE_PROJECT_NAME" "${COMPOSE_PROJECT_NAME}-proxy" "${COMPOSE_PROJECT_NAME}-badhttps"; do
    for kind in container network volume; do
      if [[ $kind == container ]]; then
        ids=$(timeout 10s docker ps -aq --filter "label=com.docker.compose.project=$project") || { failed=1; continue; }
      else
        ids=$(timeout 10s docker "$kind" ls -q --filter "label=com.docker.compose.project=$project") || { failed=1; continue; }
      fi
      for id in $ids; do
        if [[ $kind == container ]]; then
          label=$(timeout 10s docker container inspect --format '{{ index .Config.Labels "com.docker.compose.project" }}' "$id" 2>/dev/null) || { failed=1; continue; }
        else
          label=$(timeout 10s docker "$kind" inspect --format '{{ index .Labels "com.docker.compose.project" }}' "$id" 2>/dev/null) || { failed=1; continue; }
        fi
        [[ $label == "$project" ]] || { echo "FAIL: refusing unowned $kind $id" >&2; failed=1; continue; }
        if [[ $kind == container ]]; then
          timeout 30s docker rm -f "$id" >/dev/null || failed=1
        else
          timeout 30s docker "$kind" rm "$id" >/dev/null || failed=1
        fi
      done
    done
  done
  local image_owner
  image_owner=$(timeout 10s docker image inspect --format '{{ index .Config.Labels "zfrp.e2e.owner" }}' "$E2E_IMAGE" 2>/dev/null || true)
  if [[ -n $image_owner ]]; then
    [[ $image_owner == "$COMPOSE_PROJECT_NAME" ]] && timeout 30s docker image rm "$E2E_IMAGE" >/dev/null || failed=1
  elif timeout 10s docker image inspect "$E2E_IMAGE" >/dev/null 2>&1; then
    echo 'FAIL: refusing unowned test image' >&2; failed=1
  fi
  if timeout 10s docker image inspect "$E2E_IMAGE" >/dev/null 2>&1; then echo "FAIL: test image remains" >&2; failed=1; fi
  timeout 30s docker buildx rm "$builder" >/dev/null 2>&1 || true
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
  if timeout 10s docker buildx inspect "$builder" >/dev/null 2>&1; then echo 'FAIL: builder remains' >&2; failed=1; fi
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
if [[ $E2E_SUITE == backend ]]; then
  # A timeout kills the Docker client, not necessarily its container. Label the
  # isolated test container so the EXIT cleanup removes it even on timeout.
  run_bounded 1800s docker run --rm --label "com.docker.compose.project=$COMPOSE_PROJECT_NAME" \
    --cpus 2 --memory 3g --memory-swap 3g \
    -v "$src:/src" -v zfrp-gocache:/cache -w /src/backend \
    -e GOCACHE=/cache/build -e GOMODCACHE=/cache/mod -e CGO_ENABLED=0 \
    golang:1.27-alpine sh -euc '
      d=$(mktemp -d); trap "rm -rf -- $d" EXIT
      go build -o "$d/zfrp" ./cmd/zfrp
      ZFRP_E2E_BINARY="$d/zfrp" go test -count=1 -v ./...
    '
  exit 0
fi
run_bounded 60s docker buildx create --name "$builder" --driver docker-container \
  --driver-opt memory=3g --driver-opt memory-swap=3g --driver-opt cpu-period=100000 --driver-opt cpu-quota=200000 >/dev/null
run_bounded 900s docker buildx build --builder "$builder" --load --label "zfrp.e2e.owner=$COMPOSE_PROJECT_NAME" -t "$E2E_IMAGE" -f "$src/deploy/Dockerfile" "$src"
if [[ $E2E_SUITE == agents ]]; then
  export E2E_WORK="$src/agent-work"
  mkdir -m 700 "$E2E_WORK"
  A=(docker compose -f agents.compose.yml)
  run_bounded 90s "${A[@]}" up -d panel
  run_bounded 120s "${A[@]}" run --rm probe
  # Generated exclusively by the probe and restricted to alphanumeric codes.
  set -a
  . "$E2E_WORK/codes.env"
  set +a
  run_bounded 90s "${A[@]}" up -d frps1 frps2 frpc1 frpc2 frpc3
  probe() { run_bounded 120s "${A[@]}" run --rm probe python -u /tests/agents.py "$@"; }
  probe wait
  # Derive and verify IDs before touching either object.
  container=$(timeout 10s "${A[@]}" ps -q frpc1)
  network=$(timeout 10s docker network ls -q --filter "label=com.docker.compose.project=$COMPOSE_PROJECT_NAME")
  [[ -n $container && -n $network && $network != *$'\n'* ]] || { echo 'ambiguous fixture IDs' >&2; exit 1; }
  [[ $(timeout 10s docker container inspect --format '{{ index .Config.Labels "com.docker.compose.project" }}' "$container") == "$COMPOSE_PROJECT_NAME" ]]
  [[ $(timeout 10s docker network inspect --format '{{ index .Labels "com.docker.compose.project" }}' "$network") == "$COMPOSE_PROJECT_NAME" ]]
  run_bounded 30s docker network disconnect "$network" "$container"
  probe wait frpc1
  run_bounded 30s docker network connect "$network" "$container"
  probe wait
  run_bounded 30s "${A[@]}" stop panel
  run_bounded 60s "${A[@]}" start panel
  probe wait
  run_bounded 30s docker kill --signal KILL "$container"
  probe wait frpc1
  run_bounded 30s docker start "$container"
  probe wait
  probe rotate frpc1
  probe wait
  echo 'PASS: agent enrollment, disconnect/reconnect, panel restart and agent kill/restart; credential rotation verified by the probe'
  exit 0
fi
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
