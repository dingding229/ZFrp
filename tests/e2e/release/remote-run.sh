#!/usr/bin/env bash
# T3 isolated runner; credentials are read only from the ignored local environment.
set -Eeuo pipefail
{
cd "$(dirname "$0")/../../.."
. "${ZFRP_TEST_ENV:-deploy/test/.env}"
: "${ZFRP_TEST_HOST:?}" "${ZFRP_TEST_PORT:?}" "${ZFRP_TEST_USER:?}" "${ZFRP_TEST_KEY:?}" "${ZFRP_TEST_ROOT:?}"
[[ $ZFRP_TEST_TASK == t3 && $ZFRP_TEST_ROOT =~ ^/[A-Za-z0-9._/-]+$ ]] || exit 2
case ${1:-} in install|status|setup|security|security-selftest|push|agents|traffic|restore|verify|uninstall|proxy-prepare|proxy-nginx|proxy-caddy|proxy-down|audit-matrix|audit-enroll-prepare|audit-enroll-expired|audit-credentials|audit-revoked|audit-expired-session|audit-cross-device|audit-inputs|audit-browser-input|audit-secrets|audit-login-rate|audit-units|audit-resume|assertion-selftest|clean) ;; *) echo 'usage: remote-run.sh install|status|setup|security|security-selftest|push|agents|traffic|restore|verify|uninstall|proxy-prepare|proxy-nginx|proxy-caddy|proxy-down|audit-matrix|audit-enroll-prepare|audit-enroll-expired|audit-credentials|audit-revoked|audit-expired-session|audit-cross-device|audit-inputs|audit-browser-input|audit-secrets|audit-login-rate|audit-units|audit-resume|assertion-selftest|clean' >&2; exit 2;; esac
commit=$(git rev-parse HEAD)
[[ $commit =~ ^[a-f0-9]{40}$ ]] || exit 2
if [[ $1 == push ]]; then
  COPYFILE_DISABLE=1 tar -C tests/e2e/release -czf - flow.py target.py proxy.py browser.cjs security_browser.cjs security_audit.py assertion_selftest.py | timeout 120 ssh -i "$ZFRP_TEST_KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 -p "$ZFRP_TEST_PORT" "$ZFRP_TEST_USER@$ZFRP_TEST_HOST" "set -eu; d='$ZFRP_TEST_ROOT/zfrp-t3-doc-install'; test ! -L \"\$d\"; test \"\$(cat \"\$d/.owner\")\" = t3-release-acceptance; mkdir -p \"\$d/suite\"; tar -xzf - -C \"\$d/suite\""
  exit
fi
timeout 2100 ssh -i "$ZFRP_TEST_KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 -o ServerAliveInterval=30 -o ServerAliveCountMax=3 -p "$ZFRP_TEST_PORT" "$ZFRP_TEST_USER@$ZFRP_TEST_HOST" \
  "timeout 2000 bash -s -- '$ZFRP_TEST_ROOT' '$1' '$commit'" < tests/e2e/release/server-run.sh

}
