#!/bin/sh
set -eu
cd /src/backend/internal/instance
/artifacts/tests/github.com_dingding229_ZFrp_backend_internal_instance.test -test.v -test.count=1 -test.timeout=10m -test.run '^TestE2EO4Upgrade$'
