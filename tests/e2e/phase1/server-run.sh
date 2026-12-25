#!/usr/bin/env bash
set -Eeuo pipefail
root=$1
src=$2
cd "$src/tests/e2e/phase1"
export COMPOSE_PROJECT_NAME="zfrp-t1-$(basename "$src" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9' | tail -c 16)"
export E2E_IMAGE="$COMPOSE_PROJECT_NAME-panel:local"
export E2E_SETUP_TOKEN=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')
D=(docker compose -f compose.yml)
cleanup() {
  rc=$?
  trap - EXIT
  timeout 60s "${D[@]}" down --volumes --remove-orphans || rc=1
  docker image rm "$E2E_IMAGE" >/dev/null 2>&1 || true
  docker buildx rm "$COMPOSE_PROJECT_NAME-builder" >/dev/null 2>&1 || true
  exit "$rc"
}
trap cleanup EXIT
exec 9>>"$root/.build.lock"
timeout 300s flock -x 9
# The same lock remains held through cleanup, as in the baseline.
docker buildx create --name "$COMPOSE_PROJECT_NAME-builder" --driver docker-container \
  --driver-opt memory=3g --driver-opt memory-swap=3g --driver-opt cpu-period=100000 --driver-opt cpu-quota=200000 >/dev/null
timeout 900s docker buildx build --builder "$COMPOSE_PROJECT_NAME-builder" --load -t "$E2E_IMAGE" -f "$src/deploy/Dockerfile" "$src"
timeout 60s "${D[@]}" up -d panel
timeout 180s "${D[@]}" run --rm probe
