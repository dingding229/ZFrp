# Loaded only by deploy/test/steps.sh after checking remote worktree ownership.
# Do not run as a standalone script or load from another task's workspace.
o6_check_task() { [ "$task" = o6 ] || fail 'O6 steps require ZFRP_TEST_TASK=o6'; }
o6_base() { o6_check_task; check_task; o6_run=$dir/o6-run; o6_name=$prefix-load; }
o6_build() {
  o6_base
  lock_build
  in_go 'sh /src/tests/load/build.sh build'
  unlock_build
  remove_tree o6-bin
  mv "$src/.o6-bin" "$dir/o6-bin"
}
o6_start() { # mode duration
  o6_base
  require_own image "$image"
  [ -x "$dir/o6-bin/o6-load" ] && [ -x "$dir/o6-bin/zfrp-panel" ] || fail 'run o6-build first'
  [ ! -e "$o6_run" ] && [ ! -L "$o6_run" ] || fail 'collect previous reports and run o6-stop first'
  require_own container "$o6_name"
  require_own container "$prefix-image-audit"
  # Check the plain image without mounts or network, at the same resource ceiling.
  timeout 30 docker run --rm --name "$prefix-image-audit" "${labels[@]}" --network none \
    --cpus 0.1 --memory 32000000b --memory-swap 32000000b --entrypoint /bin/sh "$image" \
    -ec 'test ! -e /load-bin && test ! -e /usr/local/bin/o6-load && test ! -e /usr/local/bin/zfrp-panel'
  mkdir -m 700 "$o6_run"
  chown 10001:10001 "$o6_run"
  local cpu=1 ram=1500000000b
  if [ "$1" = scale ]; then cpu=1.5; ram=2000000000b; fi
  # Exactly one container, including real agent/frp children. Docker exit reaps remaining processes.
  # Stock runtime image is used as-is; the instrumented test binaries are bind-mounted read-only.
  timeout 30 docker run -d --init --name "$o6_name" "${labels[@]}" \
    --cpus "$cpu" --memory "$ram" --memory-swap "$ram" --pids-limit 512 \
    --cap-drop ALL --security-opt no-new-privileges --read-only --tmpfs /tmp:rw,nosuid,nodev,size=64m \
    --log-driver json-file --log-opt max-size=4m --log-opt max-file=2 \
    -v "$dir/o6-bin:/load-bin:ro" -v "$o6_run:/load-state:rw" \
    --entrypoint /load-bin/o6-load "$image" -mode "$1" -duration "$2"
  echo "O6 $1 duration $2; reports: remote.sh o6-status / o6-report"
}
o6_wait_scale() {
  local rc
  o6_base
  require_own container "$o6_name"
  if ! rc=$(timeout 1250 docker wait "$o6_name"); then
    timeout 20 docker stop -t 8 "$o6_name" >/dev/null || true
    fail 'scale wait failed or timed out'
  fi
  o6_status
  [ "$rc" = 0 ] || fail "scale exited with status $rc"
}
o6_status() {
  o6_base
  local found name
  found=$(inspect_owned container "$o6_name") || { echo 'No O6 load container'; return; }
  [ "${found#* }" = "$ident" ] || fail 'O6 container ownership mismatch'
  name=${found%% *}
  timeout 10 docker inspect -f 'status={{.State.Status}} exit={{.State.ExitCode}} oom={{.State.OOMKilled}}' "$name"
  timeout 10 docker logs --tail 12 "$name" 2>&1
  if [ -f "$o6_run/samples.jsonl" ]; then tail -n 1 "$o6_run/samples.jsonl"; fi
  local report
  for report in fixture.json scale.json soak.json failure.json; do
    if [ -f "$o6_run/$report" ]; then cat "$o6_run/$report"; fi
  done
}