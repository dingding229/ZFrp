#!/usr/bin/env bash
set -Eeuo pipefail
cd "$(dirname "$0")"
umask 077
worker=""
timer=""
interrupted=0
cancel() {
  interrupted=1
  if [[ -n $worker ]]; then
    kill -KILL -- "-$worker" 2>/dev/null || true
    kill -KILL "$worker" 2>/dev/null || true
  fi
}
trap cancel TERM INT

mkdir -p artifacts
E2E_RUNTIME=$(mktemp -d "$(pwd)/runtime.XXXXXXXX")
export E2E_RUNTIME
export COMPOSE_PROJECT_NAME="zfrp-e2e-$(printf %s "$(basename "$E2E_RUNTIME")" | od -An -tx1 | tr -d ' \n')"
ARTIFACTS="$(pwd)/artifacts/$COMPOSE_PROJECT_NAME"
export ARTIFACTS
mkdir -m 700 "$ARTIFACTS"
D=(docker compose -f compose.yml)
# Cleanup children ignore TERM/INT, but each has its own hard KILL deadline.
# Waiting in the parent is interruptible, so another signal only records it.
shield() {
  trap '' TERM INT
  timeout --foreground --signal=KILL "$@" &
  local pid=$! rc
  trap 'interrupted=1' TERM INT
  while :; do
    if wait "$pid"; then return 0; else rc=$?; fi
    if ((rc > 128)) && kill -0 "$pid" 2>/dev/null; then continue; fi
    return "$rc"
  done
}
cleanup() {
  local rc=$1 down_rc=0
  trap 'interrupted=1' TERM INT
  # Logs are optional and strictly bounded; they cannot prevent down.
  shield 10s "${D[@]}" logs --no-color > "$ARTIFACTS/compose.log" 2>&1 || echo 'WARN: log collection failed' >&2
  shield 45s "${D[@]}" down --remove-orphans > "$ARTIFACTS/cleanup.log" 2>&1 || down_rc=$?
  # Repeat to catch an in-flight Docker create from a cancelled client.
  if ((down_rc)); then echo "WARN: first cleanup failed ($down_rc); retrying" >&2; fi

  if shield 45s "${D[@]}" down --remove-orphans >> "$ARTIFACTS/cleanup.log" 2>&1; then down_rc=0; else down_rc=$?; fi
  if ((down_rc)); then
    echo "FAIL: project cleanup failed ($down_rc); configuration retained in $E2E_RUNTIME; see $ARTIFACTS/cleanup.log" >&2
    rc=1
  else
    rm -rf -- "$E2E_RUNTIME" || { echo "FAIL: runtime cleanup failed: $E2E_RUNTIME" >&2; rc=1; }
  fi
  ((interrupted == 0)) || rc=124
  echo "Artifacts: $ARTIFACTS"
  return "$rc"
}
finish() {
  local status=$?
  trap - EXIT
  cleanup "$status" || status=$?
  exit "$status"
}
trap finish EXIT

# Lock FD is inherited by the worker and stays open in this supervisor through cleanup.
exec 9>"${E2E_LOCK_FILE:-/root/docker/ZFrp/.build.lock}"
if ((interrupted == 0)); then
  setsid bash ./main.sh &
  worker=$!
  if ((interrupted)); then cancel; fi

  sleep "${E2E_TIMEOUT:-600}" &
  timer=$!
  completed=''
  rc=0
  if wait -n -p completed "$worker" "$timer"; then :; else rc=$?; fi
  if [[ ${completed:-} == "$timer" || $interrupted != 0 ]]; then
    cancel
    rc=124
  fi
  kill "$timer" 2>/dev/null || true
  wait "$timer" 2>/dev/null || true
  if [[ ${completed:-} != "$worker" ]]; then wait "$worker" 2>/dev/null || true; fi
else
  rc=124
fi
exit "$rc"
