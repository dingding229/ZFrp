#!/usr/bin/env bash
# Run a selected committed ref remotely; never exposes a host port.
set -Eeuo pipefail
{ # Read the whole script before executing so edits do not alter an in-flight run.
cd "$(dirname "$0")/../../.."
. "${ZFRP_TEST_ENV:-deploy/test/.env}"
ZFRP_TEST_TASK=t2
: "${ZFRP_TEST_HOST:?}" "${ZFRP_TEST_PORT:?}" "${ZFRP_TEST_USER:?}" "${ZFRP_TEST_KEY:?}" "${ZFRP_TEST_ROOT:?}"
[[ ${ZFRP_TEST_TASK:-} == t2 ]] || { echo 'ZFRP_TEST_TASK must be t2' >&2; exit 2; }
[[ $ZFRP_TEST_ROOT =~ ^/[A-Za-z0-9._/-]+$ ]] || exit 2
ref=${1:-HEAD}
suite=${2:-auth}
commit=$(git rev-parse "$ref^{commit}")
old_commit=$(git rev-parse d3f1553^{commit})
[[ $commit =~ ^[0-9a-f]{40}$ ]] || exit 2
[[ $suite == auth || $suite == enrollment || $suite == agents || $suite == lifecycle || $suite == lifecycle-real || $suite == traffic || $suite == traffic-real || $suite == xtcp || $suite == combo || $suite == api-success || $suite == api-surface || $suite == backend-all || $suite == typecheck || $suite == web-tests || $suite == cross || $suite == security || $suite == browser || $suite == browser-full || $suite == browser-ops || $suite == browser-offline || $suite == browser-controls || $suite == browser-deletes || $suite == browser-matrix || $suite == browser-status-real || $suite == secrets || $suite == overview || $suite == browser-phase2 || $suite == build-check || $suite == migration || $suite == browser-import || $suite == backend-known || $suite == browser-monitor ]] || { echo 'suite must be auth, enrollment, agents, lifecycle, lifecycle-real, traffic, traffic-real, xtcp, combo, api-success, api-surface, backend-all, typecheck, web-tests, cross, security, secrets, browser, browser-full, browser-ops, browser-offline, browser-controls, browser-deletes, browser-matrix or browser-status-real' >&2; exit 2; }
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git archive "$commit" | COPYFILE_DISABLE=1 tar -xf - -C "$tmp"
mkdir -p "$tmp/tests/e2e/phase1"
cp -R tests/e2e/phase1/. "$tmp/tests/e2e/phase1/"
mkdir -p "$tmp/tests/e2e/phase2"
cp tests/e2e/phase2/server-run.sh "$tmp/tests/e2e/phase2/"
cp tests/e2e/phase2/overview_probe.py tests/e2e/phase2/migration_probe.py "$tmp/tests/e2e/phase1/"
if [[ $suite == backend-known ]]; then cp tests/e2e/phase2/binary-suite.sh "$tmp/tests/e2e/phase1/binary-suite.sh"; fi
if [[ $suite == browser-phase2 ]]; then cp tests/e2e/phase2/browser-pages.spec.mjs "$tmp/tests/e2e/phase1/browser/bootstrap.spec.mjs"; fi
if [[ $suite == browser-monitor ]]; then
  cp tests/e2e/phase2/bootstrap-monitor.spec.mjs "$tmp/tests/e2e/phase1/browser/bootstrap.spec.mjs"
  cp tests/e2e/phase2/full-flow-monitor.mjs "$tmp/tests/e2e/phase1/browser/full-flow.mjs"
  cp tests/e2e/phase2/monitor-flow.mjs "$tmp/tests/e2e/phase1/browser/monitor-flow.mjs"
fi
if [[ $suite == browser-import ]]; then
  cp tests/e2e/phase2/full-flow-import.mjs "$tmp/tests/e2e/phase1/browser/full-flow.mjs"
  cp tests/e2e/phase2/import-flow.mjs "$tmp/tests/e2e/phase1/browser/import-flow.mjs"
fi
sshargs=(-i "$ZFRP_TEST_KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=30 -o ServerAliveCountMax=3 -p "$ZFRP_TEST_PORT")
# The remote side creates and owns a private temporary directory under the task root.
tar_flags=()
if tar --version | grep -q bsdtar; then tar_flags=(--no-xattrs --no-mac-metadata); fi
COPYFILE_DISABLE=1 tar "${tar_flags[@]}" -C "$tmp" -czf - . | ssh "${sshargs[@]}" "$ZFRP_TEST_USER@$ZFRP_TEST_HOST" \
  "set -eu; root='$ZFRP_TEST_ROOT'; test -f \"\$root/.zfrp-test-root\"; test ! -L \"\$root/.build.lock\"; d=\$(mktemp -d \"\$root/zfrp-t2-e2e.XXXXXXXX\"); trap 'if [ -f \"\$d/.cleanup-ok\" ]; then rm -rf -- \"\$d\"; else echo \"Test directory retained for cleanup: \$d\" >&2; fi' EXIT; tar -xzf - -C \"\$d\"; E2E_OLD_COMMIT='$old_commit' bash \"\$d/tests/e2e/phase2/server-run.sh\" \"\$root\" \"\$d\" '$suite' '$commit'"

}
