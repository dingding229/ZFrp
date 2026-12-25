#!/usr/bin/env bash
set +m
if (( BASH_VERSINFO[0] < 5 || (BASH_VERSINFO[0] == 5 && BASH_VERSINFO[1] < 1) )); then
  echo "FAIL: Bash 5.1 or newer is required" >&2
  exit 1
fi
set -Eeuo pipefail
cd "$(dirname "$0")"
umask 077
worker=""
timer=""
interrupted=0
cancel() {
  interrupted=1
  if [[ -n $worker ]]; then
    trap '' TERM INT
    kill -TERM -- "-$worker" 2>/dev/null || kill -TERM "$worker" 2>/dev/null || true
    for _ in {1..15}; do
      kill -0 -- "-$worker" 2>/dev/null || break
      sleep 0.2
    done
    kill -KILL -- "-$worker" 2>/dev/null || true
    kill -KILL "$worker" 2>/dev/null || true
    trap cancel TERM INT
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
  setsid timeout --signal=KILL "$@" &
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
  # An in-flight Docker request can create resources after the first down.
  local deadline=$((SECONDS + 90)) stable=0
  if ((down_rc)); then echo "WARN: initial cleanup failed ($down_rc); checking resources" >&2; fi
  while (( SECONDS < deadline && stable < 5 )); do
    if shield 5s docker ps -a --filter "label=com.docker.compose.project=$COMPOSE_PROJECT_NAME" --format '{{.ID}}' > "$ARTIFACTS/containers.list" 2>> "$ARTIFACTS/cleanup.log" &&
       shield 5s docker network ls --filter "label=com.docker.compose.project=$COMPOSE_PROJECT_NAME" --format '{{.ID}}' > "$ARTIFACTS/networks.list" 2>> "$ARTIFACTS/cleanup.log"; then
      if [[ ! -s $ARTIFACTS/containers.list && ! -s $ARTIFACTS/networks.list ]]; then
        ((stable+=1))
      else
        stable=0
        shield 10s "${D[@]}" down --remove-orphans >> "$ARTIFACTS/cleanup.log" 2>&1 || true
      fi
    else
      stable=0
    fi
    if (( stable < 5 )); then shield 3s sleep 2 || true; fi
  done
  if (( stable < 5 )); then
    echo "FAIL: cleanup not confirmed for project $COMPOSE_PROJECT_NAME; configuration retained in $E2E_RUNTIME" >&2
    printf 'Manual cleanup: E2E_RUNTIME=%q COMPOSE_PROJECT_NAME=%q docker compose -f %q down --remove-orphans\n' "$E2E_RUNTIME" "$COMPOSE_PROJECT_NAME" "$(pwd)/compose.yml" >&2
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
: "${ZFRP_TEST_ROOT:?Set ZFRP_TEST_ROOT to the dedicated test root}"
: "${E2E_LOCK_FILE:=$ZFRP_TEST_ROOT/.build.lock}"
[[ ! -L $E2E_LOCK_FILE ]] || { echo 'FAIL: unsafe root lock' >&2; exit 1; }
lock_dir=/run/lock/zfrp-test
mkdir -p -m 700 "$lock_dir"
[[ -d $lock_dir && ! -L $lock_dir && -O $lock_dir && ! -L $lock_dir/build.lock ]] || { echo 'FAIL: unsafe host lock' >&2; exit 1; }
exec 9>>"$E2E_LOCK_FILE" 8>>"$lock_dir/build.lock"
wait_build_lock() {
  local fd=$1 label=$2 deadline=$((SECONDS + 1800)) next=0
  until flock -n "$fd"; do
    ((interrupted == 0)) || return 130
    if ((SECONDS >= deadline)); then echo "FAIL: $label lock timed out" >&2; return 124; fi
    if ((SECONDS >= next)); then echo "Waiting for $label build lock (up to 30 minutes)..."; next=$((SECONDS + 60)); fi
    sleep 2
  done
}
wait_build_lock 9 root
wait_build_lock 8 host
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
