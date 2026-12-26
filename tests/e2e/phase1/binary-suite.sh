#!/bin/sh
# Execute existing precompiled tests; no compilation is allowed here.
set -eu
prefix=github.com_dingding229_ZFrp_backend_internal
run() {
  package=$1 pattern=$2
  cd "/src/backend/internal/$package"
  binary="/artifacts/tests/${prefix}_$(printf %s "$package" | tr / _).test"
  [ -x "$binary" ] || { echo "Missing compiled tests: $package" >&2; exit 1; }
  "$binary" -test.v -test.count=1 -test.timeout=20m -test.run "$pattern"
}
case "$E2E_SUITE" in
  lifecycle)
    run agent/frpbin '.'
    run agent/supervisor '.'
    run instance '^TestE2EO2$'
    ;;
  traffic)
    run tunnel '.'
    run instance '^TestE2ES2TunnelBinaries$'
    ;;
  cross)
    run node '.'
    run instance '^TestE2EHybridDetach$'
    ;;
  security)
    run auth '.'
    ;;
  *) exit 2 ;;
esac
