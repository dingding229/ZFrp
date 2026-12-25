#!/usr/bin/env bash
set -Eeuo pipefail
cd "$(dirname "$0")"
export COMPOSE_PROJECT_NAME=zfrp-e2e-baseline
D=(docker compose -f compose.yml)
mkdir -p runtime artifacts
cleanup() { local rc=$?; trap - EXIT; "${D[@]}" logs --no-color > artifacts/compose.log 2>&1 || true; "${D[@]}" down --remove-orphans >/dev/null 2>&1 || true; rm -rf runtime; exit "$rc"; }
trap cleanup EXIT
# Only the project above and its network are removed. Logs remain for diagnosis.
"${D[@]}" down --remove-orphans >/dev/null 2>&1 || true
TOKEN=$(openssl rand -hex 24)
for n in 1 2; do cat >"runtime/frps$n.toml" <<CFG
bindPort = 7000
vhostHTTPPort = 8080
auth.token = "$TOKEN"
CFG
done
cat > runtime/frpc1.toml <<CFG
serverAddr = "frps1"
serverPort = 7000
auth.token = "$TOKEN"
webServer.addr = "127.0.0.1"
webServer.port = 7400
[[proxies]]
name = "tcp"
type = "tcp"
localIP = "target"
localPort = 9001
remotePort = 10001
[[proxies]]
name = "udp"
type = "udp"
localIP = "target"
localPort = 9002
remotePort = 10002
[[proxies]]
name = "http"
type = "http"
localIP = "target"
localPort = 9003
customDomains = ["e2e.test"]
CFG
cat > runtime/frpc2.toml <<CFG
serverAddr = "frps2"
serverPort = 7000
auth.token = "$TOKEN"
[[proxies]]
name = "tcp2"
type = "tcp"
localIP = "target"
localPort = 9001
remotePort = 10001
CFG
cat > runtime/frpc3.toml <<CFG
serverAddr = "frps1"
serverPort = 7000
auth.token = "$TOKEN"
[[proxies]]
name = "tcp3"
type = "tcp"
localIP = "target"
localPort = 9001
remotePort = 10003
CFG
probe() { "${D[@]}" exec -T target python /probe.py "$@" >/dev/null 2>&1; }
wait_probe() { local i; for i in {1..45}; do if probe "$@"; then return 0; fi; sleep 1; done; echo "FAIL: probe $*" >&2; return 1; }
assert_closed() { local i; for i in {1..15}; do if ! probe "$@"; then return 0; fi; sleep 1; done; echo "FAIL: still reachable $*" >&2; return 1; }
# Serialize build and all potentially intensive work with other ZFrp workloads.
(
flock -x 9
"${D[@]}" up -d --build
wait_probe tcp frps1 10001; wait_probe udp frps1 10002; wait_probe http frps1 8080; wait_probe tcp frps2 10001; wait_probe tcp frps1 10003
echo 'PASS baseline TCP UDP HTTP and all five nodes'
"${D[@]}" restart frps1
wait_probe tcp frps1 10001; wait_probe udp frps1 10002; wait_probe http frps1 8080; wait_probe tcp frps1 10003
echo 'PASS frps restart and frpc reconnect'
cat >> runtime/frpc1.toml <<CFG
[[proxies]]
name = "hot"
type = "tcp"
localIP = "target"
localPort = 9001
remotePort = 10004
CFG
"${D[@]}" exec -T frpc1 frpc reload -c /config/frpc1.toml
wait_probe tcp frps1 10004
echo 'PASS hot add'
# Delete exactly the last six lines belonging to the newly appended proxy.
head -n -6 runtime/frpc1.toml > runtime/frpc1.tmp && mv runtime/frpc1.tmp runtime/frpc1.toml
"${D[@]}" exec -T frpc1 frpc reload -c /config/frpc1.toml
assert_closed tcp frps1 10004; wait_probe tcp frps1 10001
echo 'PASS hot delete'
# Conflict must be rejected while the original proxy continues carrying data.
cat >> runtime/frpc3.toml <<CFG
[[proxies]]
name = "conflict"
type = "tcp"
localIP = "target"
localPort = 9001
remotePort = 10001
CFG
"${D[@]}" restart frpc3
for i in {1..30}; do if "${D[@]}" logs frpc3 | grep 'port already used' >/dev/null; then break; fi; sleep 1; done
"${D[@]}" logs frpc3 | grep 'port already used' >/dev/null; wait_probe tcp frps1 10001
echo 'PASS port conflict rejected'
# Wrong token: use a one-shot client and inspect the explicit auth error.
sed "s/$TOKEN/$(openssl rand -hex 24)/" runtime/frpc2.toml > runtime/bad-token.toml
set +e
"${D[@]}" run --rm --no-deps frpc2 frpc -c /config/bad-token.toml > artifacts/bad-token.log 2>&1
status=$?
set -e
[ "$status" -ne 0 ]; grep -Ei 'token|authorization' artifacts/bad-token.log >/dev/null
echo 'PASS invalid token rejected'
printf 'serverPort = "not-a-number"\n' > runtime/invalid.toml
if "${D[@]}" run --rm --no-deps frpc2 frpc verify -c /config/invalid.toml > artifacts/verify.log 2>&1; then echo 'FAIL verify accepted invalid config' >&2; exit 1; fi
grep -Ei 'error|cannot|invalid' artifacts/verify.log >/dev/null
echo 'PASS invalid configuration rejected by verify'
) 9>/root/docker/ZFrp/.build.lock
