#!/usr/bin/env bash
# Transport-only launcher. Requires GNU timeout on the workstation; no local builds/tests.
set -euo pipefail
cd "$(dirname "$0")/../../.."
env_file=${ZFRP_TEST_ENV:-deploy/test/.env}
test -f "$env_file"
# shellcheck disable=SC1090
. "$env_file"
: "${ZFRP_TEST_HOST:?}" "${ZFRP_TEST_PORT:?}" "${ZFRP_TEST_USER:?}" "${ZFRP_TEST_KEY:?}" "${ZFRP_TEST_ROOT:?}"
[[ $ZFRP_TEST_ROOT =~ ^/[A-Za-z0-9._/-]+$ ]] || exit 2
remote() { timeout 420 ssh -i "$ZFRP_TEST_KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 -p "$ZFRP_TEST_PORT" "$ZFRP_TEST_USER@$ZFRP_TEST_HOST" "$@"; }
active=${ZFRP_SOAK_ACTIVE_FILE:-/tmp/zfrp-102-soak.active}
case ${1:-} in
  start)
    duration=${2:-1200}; [[ $duration = 1200 || $duration = 14400 ]] || exit 2
    token=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
    dir=$ZFRP_TEST_ROOT/zfrp-t3-s102-$token
    remote "set -eu; test -f '$ZFRP_TEST_ROOT/.zfrp-test-root'; test ! -e '$dir'; mkdir -m 700 '$dir'; printf '%s\n' '$token' > '$dir/.owner'"
    COPYFILE_DISABLE=1 tar -C tests/e2e/soak102 -czf - soak.py target.cjs probe.cjs probe.test.cjs mirror.cjs | remote "tar -xzf - -C '$dir'"
    remote "set -eu; test \"\$(cat '$dir/.owner')\" = '$token'; timeout 180 docker pull dingding229/zfrp@sha256:9682c795d0a1e9d554419a0180d1a48d3d90b34f3ea319eb0f5ffb05427a845b >/dev/null; timeout 180 docker pull node:24-alpine >/dev/null; ZFRP_SOAK_RUN='$token' nohup python3 '$dir/soak.py' --work '$dir' --duration '$duration' >'$dir/run.log' 2>&1 </dev/null & echo \$! >'$dir/pid'; echo started"
    umask 077; printf '%s\n' "$token" > "$active"
    ;;
  status|collect)
    token=${ZFRP_SOAK_RUN:-$(cat "$active")}; [[ $token =~ ^[0-9a-f]{32}$ ]] || exit 2
    dir=$ZFRP_TEST_ROOT/zfrp-t3-s102-$token
    if [[ $1 = status ]]; then
      remote "set -eu; test \"\$(cat '$dir/.owner')\" = '$token'; if test -f '$dir/failure.json'; then echo failed; elif test -f '$dir/result.json'; then python3 -c 'import json,sys; d=json.load(open(sys.argv[1])); print(\"execution=\"+d[\"execution_status\"]+\" coverage=\"+d[\"coverage_status\"])' '$dir/result.json'; elif kill -0 \$(cat '$dir/pid') 2>/dev/null; then echo running; else echo stopped-without-result; fi; if test -f '$dir/progress.json'; then cat '$dir/progress.json'; fi; if test -f '$dir/cleanup.json'; then python3 -c 'import json,sys; print(\"cleanup=\"+json.load(open(sys.argv[1]))[\"status\"])' '$dir/cleanup.json'; fi"
    else
      dest=${ZFRP_SOAK_ARCHIVE:-/tmp/zfrp-102-soak-raw.tar.gz}
      temp=$(mktemp "${dest}.XXXXXX")
      trap 'python3 -c "from pathlib import Path; Path(\"$temp\").unlink(missing_ok=True)"' EXIT
      remote "set -eu; test \"\$(cat '$dir/.owner')\" = '$token'; cd '$dir'; set --; for n in result.json failure.json progress.json run.log cleanup.json registry.json probe-negative.log; do if test -f \"\$n\"; then set -- \"\$@\" \"\$n\"; fi; done; test \$# -gt 0; tar -czf - \"\$@\"" > "$temp"
      tar -tzf "$temp" >/dev/null
      mv "$temp" "$dest"
      trap - EXIT
      echo "archive: $dest"
    fi
    ;;
  *) echo 'usage: remote.sh start [1200|14400] | status | collect' >&2; exit 2 ;;
esac
