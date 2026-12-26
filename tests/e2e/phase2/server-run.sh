#!/usr/bin/env bash
set -Eeuo pipefail
root=$1
src=$2
export E2E_SUITE=${3:-auth}
cd "$src/tests/e2e/phase1"
export COMPOSE_PROJECT_NAME="zfrp-t2-$(basename "$src" | tr '[:upper:]' '[:lower:]' | tr -cd 'a-z0-9' | tail -c 16)"
commit=$4
[[ $commit =~ ^[0-9a-f]{40}$ ]] || exit 2
export E2E_IMAGE="zfrp-t2:$commit"
artifact="$root/zfrp-t2-artifacts-$commit"
export E2E_SETUP_TOKEN=$(od -An -N24 -tx1 /dev/urandom | tr -d ' \n')
D=(docker compose -f compose.yml)
child=''
watchdog=''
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
  if [[ -n $watchdog ]]; then kill -TERM -- "-$watchdog" 2>/dev/null || true; wait "$watchdog" 2>/dev/null || true; fi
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
          paused=$(timeout 10s docker inspect -f '{{.State.Paused}}' "$id") || { failed=1; continue; }
          if [[ $paused == true ]]; then timeout 20s docker unpause "$id" >/dev/null || failed=1; fi
          timeout 30s docker rm -f "$id" >/dev/null || failed=1
        else
          timeout 30s docker "$kind" rm "$id" >/dev/null || failed=1
        fi
      done
    done
  done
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
  if ((failed == 0)); then touch "$src/.cleanup-ok"; else rc=1; fi
  exit "$rc"
}
trap cleanup EXIT
# Serialize all T2 suites without holding either shared build lock.
[[ ! -L $root/.zfrp-t2-suite.lock ]] || exit 1
exec 7>>"$root/.zfrp-t2-suite.lock"
flock -w 10800 7 || { echo 'T2 suite lock timed out' >&2; exit 124; }
until (( $(awk '/^MemAvailable:/ {print $2}' /proc/meminfo) >= 2621440 )); do
  echo 'Waiting for 2.5 GiB available memory...'
  sleep 30 & child=$!; wait "$child" || true; child=''
done
setsid bash -c 'sleep 1800; kill -TERM "$1"' _ "$$" >/dev/null 2>&1 &
watchdog=$!
[[ -f $artifact/COMPLETE && $(cat "$artifact/COMPLETE") == "$commit" ]] || { echo 'Commit artifacts are missing' >&2; exit 1; }
[[ $(timeout 10s docker image inspect -f '{{ index .Config.Labels "zfrp.t2.owner" }}' "$E2E_IMAGE") == "$commit" ]] || { echo 'Image owner mismatch' >&2; exit 1; }
if [[ $E2E_SUITE == logs-probe2 ]]; then
  diagnostic="$root/zfrp-t2-logdiag2-$commit"
  [[ -f $diagnostic/COMPLETE && $(cat "$diagnostic/COMPLETE") == "$commit" ]] || { echo 'diagnostic binary missing'; exit 1; }
  for i in $(seq 1 30); do
    echo "=== disk diagnostic cpu=0.35 run=$i ==="
    run_bounded 180s docker run --rm --label "com.docker.compose.project=$COMPOSE_PROJECT_NAME" \
      --cpus 0.35 --memory 2g --memory-swap 2g -v "$artifact:/artifacts:ro" -v "$diagnostic:/diagnostic:ro" \
      -e ZFRP_E2E_BINARY=/artifacts/zfrp -e GOTRACEBACK=all golang:1.27-alpine \
      /diagnostic/logs-diagnostic.test -test.v -test.count=1 -test.timeout=150s -test.run '^TestE2EStage3Logs$' || { echo "diagnostic failure run=$i"; exit 1; }
  done
  exit 0
fi
if [[ $E2E_SUITE == logs-limited ]]; then
  for i in $(seq 1 20); do
    echo "=== logs test cpu=0.35 run=$i ==="
    run_bounded 180s docker run --rm --label "com.docker.compose.project=$COMPOSE_PROJECT_NAME" \
      --cpus 0.35 --memory 2g --memory-swap 2g -v "$artifact:/artifacts:ro" \
      -e ZFRP_E2E_BINARY=/artifacts/zfrp golang:1.27-alpine \
      /artifacts/tests/github.com_dingding229_ZFrp_backend_internal_app.test \
      -test.v -test.count=1 -test.timeout=150s -test.run '^TestE2EStage3Logs$' || exit 1
  done
  exit 0
fi
if [[ $E2E_SUITE == logs-baseline ]]; then
  for i in $(seq 1 5); do
    echo "=== preliminary baseline run=$i ==="
    run_bounded 180s docker run --rm --label "com.docker.compose.project=$COMPOSE_PROJECT_NAME" \
      --cpus 1.5 --memory 2g --memory-swap 2g -v "$artifact:/artifacts:ro" \
      -e ZFRP_E2E_BINARY=/artifacts/zfrp golang:1.27-alpine \
      /artifacts/tests/github.com_dingding229_ZFrp_backend_internal_app.test \
      -test.v -test.count=1 -test.timeout=150s -test.run '^TestE2EStage3Logs$' || exit 1
  done
  exit 0
fi
if [[ $E2E_SUITE == logs-repeat ]]; then
  diagnostic="$root/zfrp-t2-logdiag-$commit"
  [[ -f $diagnostic/COMPLETE && $(cat "$diagnostic/COMPLETE") == "$commit" ]] || { echo 'diagnostic binary missing'; exit 1; }
  failures=0
  for cpu in 0.35 1.5; do
    for i in $(seq 1 20); do
      echo "=== logs-repeat cpu=$cpu run=$i ==="
      run_bounded 180s docker run --rm --label "com.docker.compose.project=$COMPOSE_PROJECT_NAME" \
        --cpus "$cpu" --memory 2g --memory-swap 2g -v "$artifact:/artifacts:ro" -v "$diagnostic:/diagnostic:ro" \
        -e ZFRP_E2E_BINARY=/artifacts/zfrp -e GOTRACEBACK=all golang:1.27-alpine \
        /diagnostic/logs-diagnostic.test \
        -test.v -test.count=1 -test.timeout=150s -test.run '^TestE2EStage3Logs$' || { echo "FAIL cpu=$cpu run=$i"; failures=$((failures+1)); }
    done
  done
  echo "logs-repeat failures=$failures"
  ((failures == 0)) || exit 1
  exit 0
fi
if [[ $E2E_SUITE == web-tests ]]; then
  run_bounded 300s docker run --rm --network none --label "com.docker.compose.project=$COMPOSE_PROJECT_NAME" \
    --cpus 1.5 --memory 2g --memory-swap 2g -v "$src/web:/source:ro" -w /source \
    node:24-alpine sh -euc 'find src -type f -name "*.test.mjs" -exec node --test {} +'
  exit 0
fi
if [[ $E2E_SUITE == typecheck ]]; then
  run_bounded 900s docker run --rm --label "com.docker.compose.project=$COMPOSE_PROJECT_NAME" \
    --cpus 1.5 --memory 2g --memory-swap 2g -v "$src/web:/source:ro" node:24-alpine sh -euc '
      mkdir /tmp/web; cp -R /source/. /tmp/web/; cd /tmp/web
      npx -y pnpm@12.30.1 install --frozen-lockfile
      npm run type-check
    '
  exit 0
fi
if [[ $E2E_SUITE == upgrade-only ]]; then
  run_bounded 900s docker run --rm --label "com.docker.compose.project=$COMPOSE_PROJECT_NAME" \
    --cpus 1.5 --memory 2g --memory-swap 2g -v "$src:/src:ro" -v "$artifact:/artifacts:ro" \
    -e ZFRP_E2E_BINARY=/artifacts/zfrp golang:1.27-alpine sh /src/tests/e2e/phase2/binary-upgrade.sh
  exit 0
fi
if [[ $E2E_SUITE == backend-install ]]; then
  run_bounded 600s docker run --rm --label "com.docker.compose.project=$COMPOSE_PROJECT_NAME" \
    --cpus 1.5 --memory 2g --memory-swap 2g -v "$src:/src:ro" -v "$artifact:/artifacts:ro" \
    -w /src/backend/internal/node golang:1.27-alpine sh -euc '
      apk add --no-cache curl wget >/dev/null
      export ZFRP_E2E_BINARY=/artifacts/zfrp
      /artifacts/tests/github.com_dingding229_ZFrp_backend_internal_node.test -test.v -test.count=1 -test.timeout=8m -test.run "^(TestInstallScript|TestInstallCommandRefusesDowngrade)$" > /tmp/install-results 2>&1 || { cat /tmp/install-results; exit 1; }
      cat /tmp/install-results
      grep -q "^--- PASS: TestInstallScript " /tmp/install-results
      grep -q "^--- PASS: TestInstallCommandRefusesDowngrade " /tmp/install-results
    '
  exit 0
fi
if [[ $E2E_SUITE == migration ]]; then
  # The old and new panels share only this invocation's named data volume.
  # The source archive has no .git; the runner supplies the exact approved ID.
  old=${E2E_OLD_COMMIT:?}
  [[ $old =~ ^[0-9a-f]{40}$ ]] || exit 2
  new_image=$E2E_IMAGE
  export E2E_IMAGE="zfrp-t2:$old"
  run_bounded 90s "${D[@]}" up -d panel
  run_bounded 120s "${D[@]}" run --rm probe python -u /tests/migration_probe.py seed
  run_bounded 60s "${D[@]}" stop panel
  export E2E_IMAGE="$new_image"
  run_bounded 90s "${D[@]}" up -d --force-recreate panel
  run_bounded 120s "${D[@]}" run --rm probe python -u /tests/migration_probe.py verify
  exit 0
fi
if [[ $E2E_SUITE == build-check ]]; then
  # Only Go format, module consistency, vet and compilation run under build locks;
  # actual tests are precompiled and execute separately without those locks.
  exec 9>>"$root/.build.lock" 8>>/run/lock/zfrp-test/build.lock
  flock -w 10800 9 && flock -w 10800 8 || exit 124
  run_bounded 1800s docker run --rm --network none --label "com.docker.compose.project=$COMPOSE_PROJECT_NAME" \
    --cpus 1.5 --memory 2g --memory-swap 2g -v "$src:/src:ro" -v zfrp-gocache:/cache \
    -w /src/backend -e GOCACHE=/cache/build -e GOMODCACHE=/cache/mod -e CGO_ENABLED=0 golang:1.27-alpine sh -euc '
      test -z "$(gofmt -l .)" || { gofmt -l .; exit 1; }
      go mod tidy -diff
      go vet ./...
      go build ./...
      echo "PASS: Go format, module consistency, vet and build"
    '
  flock -u 8; flock -u 9
  exit 0
fi
if [[ $E2E_SUITE == lifecycle || $E2E_SUITE == traffic || $E2E_SUITE == cross || $E2E_SUITE == security || $E2E_SUITE == backend-all || $E2E_SUITE == backend-known ]]; then
  # The test process runs inside one named, label-checked, resource-limited
  # container; a timeout cannot leave children running on the host.
  run_bounded 1500s docker run --rm --label "com.docker.compose.project=$COMPOSE_PROJECT_NAME" \
    --cpus 1.5 --memory 2g --memory-swap 2g \
    -v "$src:/src:ro" -v "$artifact:/artifacts:ro" -v zfrp-gocache:/cache \
    -e GOCACHE=/cache/build -e ZFRP_E2E_BINARY=/artifacts/zfrp \
    -e E2E_SUITE="$E2E_SUITE" golang:1.27-alpine sh /src/tests/e2e/phase1/binary-suite.sh
  exit 0
fi
if [[ $E2E_SUITE == browser || $E2E_SUITE == browser-full || $E2E_SUITE == browser-ops || $E2E_SUITE == browser-offline || $E2E_SUITE == browser-controls || $E2E_SUITE == browser-deletes || $E2E_SUITE == browser-matrix || $E2E_SUITE == browser-status-real || $E2E_SUITE == browser-phase2 || $E2E_SUITE == browser-import || $E2E_SUITE == browser-monitor || $E2E_SUITE == browser-final || $E2E_SUITE == browser-upgrade-ui ]]; then
  export E2E_WORK="$src/browser-work"
  mkdir -m 700 "$E2E_WORK"
  export E2E_PASSWORD="Browser-$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')!"
  export E2E_FULL=0 E2E_OPERATIONS=0 E2E_OFFLINE=0 E2E_CONTROLS=0 E2E_DELETES=0 E2E_MATRIX=0 E2E_STATUS_REAL=0
  if [[ $E2E_SUITE == browser-full || $E2E_SUITE == browser-ops || $E2E_SUITE == browser-offline || $E2E_SUITE == browser-controls || $E2E_SUITE == browser-deletes || $E2E_SUITE == browser-matrix || $E2E_SUITE == browser-status-real || $E2E_SUITE == browser-import || $E2E_SUITE == browser-monitor || $E2E_SUITE == browser-final ]]; then
    E2E_FULL=1
    if [[ $E2E_SUITE == browser-ops ]]; then E2E_OPERATIONS=1; fi
    if [[ $E2E_SUITE == browser-offline ]]; then E2E_OFFLINE=1; fi
    if [[ $E2E_SUITE == browser-controls ]]; then E2E_CONTROLS=1; fi
    if [[ $E2E_SUITE == browser-deletes ]]; then E2E_DELETES=1; fi
    if [[ $E2E_SUITE == browser-matrix ]]; then E2E_MATRIX=1; fi
    if [[ $E2E_SUITE == browser-status-real ]]; then E2E_STATUS_REAL=1; fi
    B=(docker compose -f agents.compose.yml -f traffic.compose.yml -f browser/compose.yml)
    if [[ $E2E_SUITE == browser-final ]]; then B+=(-f browser-final.compose.yml); fi
  else
    B=(docker compose -f compose.yml -f browser/compose.yml)
  fi
  widths=(1440 360)
  [[ $E2E_SUITE != browser-phase2 && $E2E_SUITE != browser-upgrade-ui ]] || widths=(1440 768 360)
  [[ $E2E_SUITE != browser-import ]] || widths=(1440)
  [[ $E2E_SUITE != browser-monitor && $E2E_SUITE != browser-final ]] || widths=(1440 768 360)
  browser_width_failures=0
  for E2E_WIDTH in "${widths[@]}"; do
    export E2E_WIDTH
    rm -f "$E2E_WORK/"*.request "$E2E_WORK/"*.ack "$E2E_WORK/ui-codes.env"
    run_bounded 90s "${B[@]}" up -d panel
    if [[ $E2E_FULL == 0 ]]; then
      run_bounded 900s "${B[@]}" run --rm browser
    else
      id=$(run_bounded 120s "${B[@]}" run -d --no-deps browser)
      deadline=$((SECONDS + 600))
      until [[ -s $E2E_WORK/ui-codes.env ]]; do
        if [[ $(timeout 10s docker inspect -f '{{.State.Running}}' "$id") != true || $SECONDS -ge $deadline ]]; then
          timeout 30s docker logs "$id" || true
          echo 'Browser did not generate device codes' >&2; exit 1
        fi
        sleep 3
      done
      [[ $(wc -l < "$E2E_WORK/ui-codes.env") == 2 ]] &&
        grep -Eq '^E2E_CODE_FRPS1=[A-Za-z0-9]+$' "$E2E_WORK/ui-codes.env" &&
        grep -Eq '^E2E_CODE_FRPC1=[A-Za-z0-9]+$' "$E2E_WORK/ui-codes.env" || { echo 'Invalid code file' >&2; exit 1; }
      set -a; . "$E2E_WORK/ui-codes.env"; set +a
      run_bounded 90s "${B[@]}" up -d frps1 frpc1 target
      if [[ $E2E_OFFLINE == 1 || $E2E_STATUS_REAL == 1 ]]; then
        agent=$(timeout 10s "${B[@]}" ps -q frpc1)
        server=$(timeout 10s "${B[@]}" ps -q frps1)
        [[ $(timeout 10s docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$server") == "$COMPOSE_PROJECT_NAME" ]]
        network=$(timeout 10s docker network ls -q --filter "label=com.docker.compose.project=$COMPOSE_PROJECT_NAME" --filter 'label=com.docker.compose.network=isolated')
        [[ -n $agent && -n $network && $network != *$'\n'* ]]
        [[ $(timeout 10s docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$agent") == "$COMPOSE_PROJECT_NAME" ]]
        [[ $(timeout 10s docker network inspect -f '{{index .Labels "com.docker.compose.project"}}' "$network") == "$COMPOSE_PROJECT_NAME" ]]
        deadline=$((SECONDS + 900))
        while [[ $(timeout 10s docker inspect -f '{{.State.Running}}' "$id") == true ]]; do
          ((SECONDS < deadline)) || { echo 'Browser offline suite timed out' >&2; exit 124; }
          for name in offline1 online1 offline2 process-check process-check2 status-pause status-resume status-busy-server status-busy-tunnel; do
            if [[ -f $E2E_WORK/$name.request && ! -f $E2E_WORK/$name.ack ]]; then
              case "$name" in
                offline*) run_bounded 30s docker network disconnect "$network" "$agent" ;;
                online*) run_bounded 30s docker network connect "$network" "$agent" ;;
                process-check*) timeout 10s docker exec "$agent" pidof frpc >/dev/null ;;
                status-pause) run_bounded 20s docker pause "$agent" ;;
                status-resume) run_bounded 20s docker unpause "$agent" ;;
                status-busy-*)
                  if [[ $name == status-busy-server ]]; then port=17001; else port=12008; fi
                  run_bounded 20s docker exec -d "$server" sh -c "exec nc -lk -p $port >/dev/null 2>&1"
                  hex=$(printf '%04X' "$port"); sleep 1
                  timeout 10s docker exec "$server" sh -c "grep -iq ':$hex ' /proc/net/tcp /proc/net/tcp6" ;;

              esac
              echo ok > "$E2E_WORK/$name.ack"
            fi
          done
          sleep 2
        done
      fi
      result=$(run_bounded 900s docker wait "$id")
      timeout 30s docker logs "$id" || true
      if [[ $result != 0 ]]; then
        echo "Browser width=$E2E_WIDTH exited $result" >&2
        if [[ $E2E_SUITE == browser-final ]]; then browser_width_failures=$((browser_width_failures+1)); else exit 1; fi
      fi
    fi
    run_bounded 60s "${B[@]}" down --volumes --remove-orphans
  done
  ((browser_width_failures == 0)) || exit 1
  exit 0
fi
if [[ $E2E_SUITE == agents || $E2E_SUITE == traffic-real || $E2E_SUITE == secrets || $E2E_SUITE == lifecycle-real || $E2E_SUITE == xtcp || $E2E_SUITE == api-surface || $E2E_SUITE == combo || $E2E_SUITE == api-success || $E2E_SUITE == overview || $E2E_SUITE == portable-restore || $E2E_SUITE == portable-isolated || $E2E_SUITE == portable-wait || $E2E_SUITE == pr35-uninitialized || $E2E_SUITE == pr35-initialized || $E2E_SUITE == installed-agent ]]; then
  export E2E_WORK="$src/agent-work"
  mkdir -m 700 "$E2E_WORK"
  A=(docker compose -f agents.compose.yml)
  if [[ $E2E_SUITE == traffic-real || $E2E_SUITE == secrets || $E2E_SUITE == lifecycle-real || $E2E_SUITE == xtcp || $E2E_SUITE == combo || $E2E_SUITE == api-success || $E2E_SUITE == portable-restore || $E2E_SUITE == portable-isolated || $E2E_SUITE == portable-wait || $E2E_SUITE == pr35-uninitialized || $E2E_SUITE == pr35-initialized ]]; then A+=(-f traffic.compose.yml); fi
  if [[ $E2E_SUITE == portable-restore || $E2E_SUITE == portable-isolated || $E2E_SUITE == portable-wait || $E2E_SUITE == pr35-uninitialized || $E2E_SUITE == pr35-initialized ]]; then A+=(-f restore.compose.yml); fi
  if [[ $E2E_SUITE == installed-agent ]]; then A+=(-f install-agent.compose.yml); fi
  if [[ $E2E_SUITE == combo ]]; then A+=(-f combo.compose.yml); fi
  run_bounded 90s "${A[@]}" up -d panel
  run_bounded 120s "${A[@]}" run --rm probe
  # Generated exclusively by the probe and restricted to alphanumeric codes.
  set -a
  . "$E2E_WORK/codes.env"
  set +a
  if [[ $E2E_SUITE == installed-agent ]]; then
    run_bounded 90s "${A[@]}" up -d frpc1
    run_bounded 240s "${A[@]}" run --rm probe python -u /tests/install_probe.py
    agent=$(timeout 10s "${A[@]}" ps -q frpc1)
    [[ $(timeout 10s docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$agent") == "$COMPOSE_PROJECT_NAME" ]]
    binary=$(timeout 10s docker exec "$agent" readlink /proc/1/exe)
    [[ $binary == /work/install/usr/local/bin/zfrp ]] || { echo 'Unexpected installed agent binary path' >&2; exit 1; }
    echo 'PASS: running PID 1 is the script-installed agent'
    exit 0
  fi
  run_bounded 90s "${A[@]}" up -d frps1 frps2 frpc1 frpc2 frpc3
  probe() { run_bounded 120s "${A[@]}" run --rm probe python -u /tests/agents.py "$@"; }
  probe wait
  if [[ $E2E_SUITE == pr35-uninitialized || $E2E_SUITE == pr35-initialized ]]; then
    run_bounded 90s "${A[@]}" up -d target
    run_bounded 600s "${A[@]}" run --rm probe python -u /tests/restore_probe.py seed
    run_bounded 60s "${A[@]}" stop panel
    run_bounded 90s "${A[@]}" up -d panel2
    run_bounded 120s "${A[@]}" run --rm probe python -u /tests/pr35_probe.py unavailable
    if [[ $E2E_SUITE == pr35-uninitialized ]]; then
      # Let every real agent see the empty panel before offline restore.
      deadline=$((SECONDS + 120))
      for service in frps1 frps2 frpc1 frpc2 frpc3; do
        agent=$(timeout 10s "${A[@]}" ps -q "$service")
        [[ $(timeout 10s docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$agent") == "$COMPOSE_PROJECT_NAME" ]]
        until timeout 10s docker logs "$agent" 2>&1 | grep -q '503'; do
          ((SECONDS < deadline)) || { echo 'Agent did not observe uninitialized 503' >&2; exit 1; }
          sleep 2
        done
      done
      run_bounded 60s "${A[@]}" stop panel2
      printf '%s\n' 'T2-portable-restore-passphrase' | run_bounded 120s "${A[@]}" run -T --rm --no-deps --user 0:0 panel2 restore-offline /work/portable.zfrpbak
      run_bounded 90s "${A[@]}" start panel2
      run_bounded 480s "${A[@]}" run --rm probe python -u /tests/pr35_probe.py verify
    else
      id=$(run_bounded 120s "${A[@]}" run -d --no-deps probe python -u /tests/pr35_probe.py initialized)
      deadline=$((SECONDS + 600)); acknowledged=0
      while [[ $(timeout 10s docker inspect -f '{{.State.Running}}' "$id") == true ]]; do
        ((SECONDS < deadline)) || { echo 'Initialized restore probe timed out' >&2; exit 124; }
        if [[ -f $E2E_WORK/invalid-observed.request && $acknowledged == 0 ]]; then
          for service in frps1 frps2 frpc1 frpc2 frpc3; do
            agent=$(timeout 10s "${A[@]}" ps -q "$service")
            [[ $(timeout 10s docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$agent") == "$COMPOSE_PROJECT_NAME" ]]
            until timeout 10s docker logs "$agent" 2>&1 | grep -q '节点凭证无效'; do
              ((SECONDS < deadline)) || { echo 'Agent did not observe initialized 401' >&2; exit 1; }
              sleep 2
            done
          done
          echo ok > "$E2E_WORK/invalid-observed.ack"; acknowledged=1
        fi
        sleep 2
      done
      result=$(run_bounded 30s docker wait "$id")
      timeout 30s docker logs "$id" || true
      [[ $result == 0 ]] || { echo "Initialized restore probe exited $result" >&2; exit 1; }
    fi
    exit 0
  fi
  if [[ $E2E_SUITE == portable-restore || $E2E_SUITE == portable-isolated || $E2E_SUITE == portable-wait ]]; then
    run_bounded 90s "${A[@]}" up -d target
    run_bounded 600s "${A[@]}" run --rm probe python -u /tests/restore_probe.py seed
    run_bounded 60s "${A[@]}" stop panel
    network=$(timeout 10s docker network ls -q --filter "label=com.docker.compose.project=$COMPOSE_PROJECT_NAME" --filter 'label=com.docker.compose.network=isolated')
    [[ -n $network && $network != *$'\n'* ]]
    [[ $(timeout 10s docker network inspect -f '{{index .Labels "com.docker.compose.project"}}' "$network") == "$COMPOSE_PROJECT_NAME" ]]
    agent_ids=()
    agent_services=(frps1 frps2 frpc1 frpc2 frpc3)
    for service in "${agent_services[@]}"; do
      agent=$(timeout 10s "${A[@]}" ps -q "$service")
      [[ -n $agent && $(timeout 10s docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$agent") == "$COMPOSE_PROJECT_NAME" ]]
      agent_ids+=("$agent")
      if [[ $E2E_SUITE != portable-wait ]]; then run_bounded 20s docker network disconnect "$network" "$agent"; fi
    done
    run_bounded 90s "${A[@]}" up -d panel2
    if [[ $E2E_SUITE == portable-wait ]]; then
      deadline=$((SECONDS + 90))
      for agent in "${agent_ids[@]}"; do
        until timeout 10s docker logs "$agent" 2>&1 | grep -q '15m0s'; do
          ((SECONDS < deadline)) || { echo 'Agent did not exhibit invalid-credential backoff' >&2; exit 1; }
          sleep 2
        done
      done
      mode=wait
    else mode=isolated; fi
    id=$(run_bounded 120s "${A[@]}" run -d --no-deps probe python -u /tests/restore_probe.py restore "$mode")
    deadline=$((SECONDS + 1500)); parallel_checked=0
    while [[ $(timeout 10s docker inspect -f '{{.State.Running}}' "$id") == true ]]; do
      ((SECONDS < deadline)) || { echo 'Portable restore timed out' >&2; exit 124; }
      if [[ -f $E2E_WORK/reconnect.request && ! -f $E2E_WORK/reconnect.ack ]]; then
        for i in "${!agent_ids[@]}"; do run_bounded 20s docker network connect --alias "${agent_services[$i]}" "$network" "${agent_ids[$i]}"; done
        echo ok > "$E2E_WORK/reconnect.ack"
      fi
      if [[ -f $E2E_WORK/restart-agent.request && ! -f $E2E_WORK/restart-agent.ack ]]; then
        restart_start=$SECONDS
        restart_since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
        run_bounded 45s docker restart "${agent_ids[2]}" >/dev/null
        restart_deadline=$((SECONDS + 90))
        until timeout 10s docker logs --since "$restart_since" "${agent_ids[2]}" 2>&1 | grep -q '已连接面板'; do
          ((SECONDS < restart_deadline)) || { echo 'Restarted agent did not reconnect' >&2; exit 1; }
          sleep 2
        done
        echo "PASS: device restart completed real panel reconnect in $((SECONDS - restart_start))s"
        echo ok > "$E2E_WORK/restart-agent.ack"
      fi
      if [[ $mode == wait && -f $E2E_WORK/parallel-check.request && $parallel_checked == 0 ]]; then
        run_bounded 120s docker run --rm --network none --label "com.docker.compose.project=$COMPOSE_PROJECT_NAME" \
          --cpus 0.2 --memory 256m --memory-swap 256m -v "$src:/src:ro" -v "$artifact:/artifacts:ro" \
          -w /src/backend/internal/overview golang:1.27-alpine \
          /artifacts/tests/github.com_dingding229_ZFrp_backend_internal_overview.test -test.v -test.run '^TestOverviewCountsAndCivilDay$' -test.timeout=90s
        parallel_checked=1
        echo ok > "$E2E_WORK/parallel-check.ack"
      fi
      sleep 2
    done
    result=$(run_bounded 30s docker wait "$id")
    timeout 30s docker logs "$id" || true
    [[ $result == 0 ]] || { echo "Portable restore probe exited $result" >&2; exit 1; }
    exit 0
  fi
  if [[ $E2E_SUITE == overview ]]; then
    run_bounded 120s "${A[@]}" run --rm probe python -u /tests/overview_probe.py
    exit 0
  fi
  if [[ $E2E_SUITE == combo ]]; then
    run_bounded 600s "${A[@]}" run --rm probe python -u /tests/combo.py setup
    id=$(timeout 10s "${A[@]}" ps -q frpc1)
    [[ $(timeout 10s docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$id") == "$COMPOSE_PROJECT_NAME" ]]
    before=$(timeout 10s docker exec "$id" pidof frpc)
    [[ $before =~ ^[0-9]+$ ]]
    sleep 3
    run_bounded 210s "${A[@]}" run --rm probe python -u /tests/combo.py trigger
    after=$(timeout 10s docker exec "$id" pidof frpc)
    [[ $after =~ ^[0-9]+$ && $after != "$before" ]] || { echo 'Control did not restart exactly one process' >&2; exit 1; }
    run_bounded 30s "${A[@]}" stop panel
    run_bounded 60s "${A[@]}" start panel
    rm -f "$E2E_WORK/offline"
    probe wait
    run_bounded 210s "${A[@]}" run --rm probe python -u /tests/combo.py finish
    final=$(timeout 10s docker exec "$id" pidof frpc)
    [[ $final == "$after" ]] || { echo 'Command ran again after replay' >&2; exit 1; }
    echo 'PASS: single execution and final result across link loss and panel restart'
    exit 0
  fi
  if [[ $E2E_SUITE == lifecycle-real ]]; then
    run_bounded 600s "${A[@]}" run --rm probe python -u /tests/lifecycle_real.py setup
    for pair in frps1:frps frpc1:frpc; do
      service=${pair%%:*}; process=${pair##*:}
      id=$(timeout 10s "${A[@]}" ps -q "$service")
      [[ $(timeout 10s docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$id") == "$COMPOSE_PROJECT_NAME" ]]
      before=$(timeout 10s docker exec "$id" pidof "$process")
      [[ $before =~ ^[0-9]+$ ]] || { echo 'Expected exactly one frp process' >&2; exit 1; }
      run_bounded 60s "${A[@]}" run --rm probe python -u /tests/lifecycle_real.py restart "$process"
      deadline=$((SECONDS + 120))
      while :; do
        after=$(timeout 10s docker exec "$id" pidof "$process" 2>/dev/null || true)
        [[ $after =~ ^[0-9]+$ && $after != "$before" ]] && break
        (( SECONDS < deadline )) || { echo 'Restart did not replace process' >&2; exit 1; }
        sleep 2
      done
      before=$after
      run_bounded 15s docker exec "$id" kill -KILL "$before"
      deadline=$((SECONDS + 120))
      while :; do
        after=$(timeout 10s docker exec "$id" pidof "$process" 2>/dev/null || true)
        [[ $after =~ ^[0-9]+$ && $after != "$before" ]] && break
        (( SECONDS < deadline )) || { echo 'Killed process did not recover' >&2; exit 1; }
        sleep 2
      done
      echo "PASS: $process restart and killed-process recovery replaced its PID"
    done
    id=$(timeout 10s "${A[@]}" ps -q frpc1)
    network=$(timeout 10s docker network ls -q --filter "label=com.docker.compose.project=$COMPOSE_PROJECT_NAME" --filter 'label=com.docker.compose.network=isolated')
    [[ -n $id && -n $network && $network != *$'\n'* ]]
    [[ $(timeout 10s docker network inspect -f '{{index .Labels "com.docker.compose.project"}}' "$network") == "$COMPOSE_PROJECT_NAME" ]]
    run_bounded 30s docker network disconnect "$network" "$id"
    probe wait frpc1
    run_bounded 60s "${A[@]}" run --rm probe python -u /tests/lifecycle_real.py offline
    run_bounded 30s docker network connect "$network" "$id"
    probe wait
    server=$(timeout 10s "${A[@]}" ps -q frps1)
    [[ $(timeout 10s docker inspect -f '{{index .Config.Labels "com.docker.compose.project"}}' "$server") == "$COMPOSE_PROJECT_NAME" ]]
    run_bounded 30s docker network disconnect "$network" "$server"
    probe wait frps1
    run_bounded 60s "${A[@]}" run --rm probe python -u /tests/lifecycle_real.py server-offline
    run_bounded 30s docker network connect "$network" "$server"
    probe wait
    run_bounded 180s "${A[@]}" run --rm probe python -u /tests/lifecycle_real.py server-finish
    run_bounded 180s "${A[@]}" run --rm probe python -u /tests/lifecycle_real.py finish
    exit 0
  fi
  if [[ $E2E_SUITE == api-success ]]; then
    run_bounded 60s "${A[@]}" up -d target
    run_bounded 900s "${A[@]}" run --rm probe python -u /tests/api_success.py
    exit 0
  fi
  if [[ $E2E_SUITE == api-surface ]]; then
    run_bounded 120s "${A[@]}" run --rm probe python -u /tests/api_surface.py
    exit 0
  fi
  if [[ $E2E_SUITE == xtcp ]]; then
    run_bounded 60s "${A[@]}" up -d target
    run_bounded 900s "${A[@]}" run --rm probe python -u /tests/provision_xtcp.py
    exit 0
  fi
  if [[ $E2E_SUITE == secrets ]]; then
    run_bounded 360s "${A[@]}" run --rm probe python -u /tests/provision_secret.py
    run_bounded 30s "${A[@]}" logs --no-color panel frps1 frpc1 > "$E2E_WORK/container.log"
    run_bounded 120s "${A[@]}" run --rm probe python -u /tests/secrets_scan.py
    exit 0
  fi
  if [[ $E2E_SUITE == traffic-real ]]; then
    run_bounded 60s "${A[@]}" up -d target https-target
    run_bounded 900s "${A[@]}" run --rm probe python -u /tests/provision_traffic.py
    exit 0
  fi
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

# Release the base panel before starting the proxy fixtures so their CPU
# and memory budgets do not overlap.
run_bounded 60s "${D[@]}" down --volumes --remove-orphans
run_bounded 180s bash proxy/bad-https.sh
run_bounded 600s bash proxy/run.sh
fi
