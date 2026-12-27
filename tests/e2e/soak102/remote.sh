#!/usr/bin/env bash
# Transport-only launcher. Never run the soak locally.
set -euo pipefail
cd "$(dirname "$0")/../../.."
env_file=${ZFRP_TEST_ENV:-deploy/test/.env}
test -f "$env_file"
# shellcheck disable=SC1090
. "$env_file"
: "${ZFRP_TEST_HOST:?}" "${ZFRP_TEST_PORT:?}" "${ZFRP_TEST_USER:?}" "${ZFRP_TEST_KEY:?}" "${ZFRP_TEST_ROOT:?}"
[[ $ZFRP_TEST_ROOT =~ ^/[A-Za-z0-9._/-]+$ ]] || exit 2
remote() { timeout 60 ssh -i "$ZFRP_TEST_KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 -p "$ZFRP_TEST_PORT" "$ZFRP_TEST_USER@$ZFRP_TEST_HOST" "$@"; }
dir=$ZFRP_TEST_ROOT/zfrp-t3-s102
case ${1:-} in
  start)
    remote "set -eu; test -f '$ZFRP_TEST_ROOT/.zfrp-test-root'; test ! -e '$dir'; mkdir -m 700 '$dir'; printf '%s\n' zfrp-t3-s102-v1 > '$dir/.owner'"
    COPYFILE_DISABLE=1 tar -C tests/e2e/soak102 -czf - soak.py target.cjs probe.cjs mirror.cjs | remote "tar -xzf - -C '$dir'"
    remote "set -eu; test \"\$(cat '$dir/.owner')\" = zfrp-t3-s102-v1; timeout 180 docker pull dingding229/zfrp@sha256:9682c795d0a1e9d554419a0180d1a48d3d90b34f3ea319eb0f5ffb05427a845b >/dev/null; timeout 180 docker pull node:24-alpine >/dev/null; nohup python3 '$dir/soak.py' --work '$dir' >'$dir/run.log' 2>&1 </dev/null & echo \$! >'$dir/pid'; echo started"
    ;;
  status)
    remote "set -eu; test \"\$(cat '$dir/.owner')\" = zfrp-t3-s102-v1; if test -f '$dir/progress.json'; then cat '$dir/progress.json'; else echo preparing; fi; if test -f '$dir/failure.json'; then echo failed; fi; if test -f '$dir/result.json'; then echo finished; fi; if test -f '$dir/pid' && kill -0 \$(cat '$dir/pid') 2>/dev/null; then echo running; else echo not-running; fi"
    ;;
  collect)
    remote "set -eu; test \"\$(cat '$dir/.owner')\" = zfrp-t3-s102-v1; cd '$dir'; set --; for n in result.json failure.json progress.json run.log commands.jsonl; do if test -f \"\$n\"; then set -- \"\$@\" \"\$n\"; fi; done; test \$# -gt 0; tar -czf - \"\$@\"" > /tmp/zfrp-102-soak-raw.tar.gz
    ;;
  *) echo 'usage: remote.sh start|status|collect' >&2; exit 2 ;;
esac
