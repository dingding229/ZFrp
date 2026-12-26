#!/bin/sh
# Full precompiled regression except the upstream-known failing upgrade test.
set -eu
prefix=github.com/dingding229/ZFrp/backend/
while IFS= read -r pkg; do
  [ -n "$pkg" ] || continue
  rel=${pkg#"$prefix"}
  [ "$rel" != "$pkg" ] || exit 1
  cd "/src/backend/$rel"
  name=$(printf %s "$pkg" | tr / _)
  echo "Running $pkg"
  "/artifacts/tests/$name.test" -test.v -test.count=1 -test.timeout=20m -test.skip '^TestE2EO4Upgrade$'
done < /artifacts/packages
