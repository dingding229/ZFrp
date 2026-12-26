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
  backend-all)
    prefix_path=github.com/dingding229/ZFrp/backend/
    while IFS= read -r pkg; do
      [ -n "$pkg" ] || continue
      rel=${pkg#"$prefix_path"}
      [ "$rel" != "$pkg" ] || { echo "Unexpected package $pkg" >&2; exit 1; }
      cd "/src/backend/$rel"
      name=$(printf %s "$pkg" | tr / _)
      echo "Running $pkg"
      "/artifacts/tests/$name.test" -test.v -test.count=1 -test.timeout=20m
    done < /artifacts/packages
    ;;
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
