#!/usr/bin/env bash
set -Eeuo pipefail
# A fresh process group deadline protects the entire run, including lock waits.
if [[ ${E2E_DEADLINE_ACTIVE:-} != 1 ]]; then
  export E2E_DEADLINE_ACTIVE=1
  exec timeout --signal=TERM --kill-after=120s "${E2E_TIMEOUT:-600}" "$0" "$@"
fi
cd "$(dirname "$0")"
umask 077
mkdir -p artifacts
E2E_RUNTIME=$(mktemp -d "$(pwd)/runtime.XXXXXXXX")
export E2E_RUNTIME
export COMPOSE_PROJECT_NAME="zfrp-e2e-$(printf %s "$(basename "$E2E_RUNTIME")" | od -An -tx1 | tr -d ' \n')"
ARTIFACTS="$(pwd)/artifacts/$COMPOSE_PROJECT_NAME"
mkdir -m 700 "$ARTIFACTS"
D=(docker compose -f compose.yml)
# Bound every Docker call, including diagnostics and cleanup.
dc() { timeout --kill-after=5s 45s "${D[@]}" "$@"; }
cleanup() {
  local rc=$? down_rc=0
  trap - EXIT TERM INT
  dc logs --no-color > "$ARTIFACTS/compose.log" 2>&1 || echo 'WARN: log collection failed' >&2
  dc down --remove-orphans > "$ARTIFACTS/cleanup.log" 2>&1 || down_rc=$?
  if ((down_rc)); then
    echo "FAIL: project cleanup failed ($down_rc); configuration retained in $E2E_RUNTIME; see $ARTIFACTS/cleanup.log" >&2
    rc=1
  else
    rm -rf -- "$E2E_RUNTIME" || { echo "FAIL: runtime cleanup failed: $E2E_RUNTIME" >&2; rc=1; }
  fi
  echo "Artifacts: $ARTIFACTS"
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 124' TERM INT
# The lock also protects cleanup; each invocation has its own project and directory.
exec 9>"${E2E_LOCK_FILE:-/root/docker/ZFrp/.build.lock}"
timeout 300 flock -x 9
TOKEN=$(openssl rand -hex 24) || { echo 'FAIL: token generation' >&2; exit 1; }
BAD_TOKEN=$(openssl rand -hex 24) || { echo 'FAIL: bad token generation' >&2; exit 1; }
[[ -n $TOKEN && -n $BAD_TOKEN && $TOKEN != "$BAD_TOKEN" ]] || { echo 'FAIL: invalid random tokens' >&2; exit 1; }
for n in 1 2; do cat >"$E2E_RUNTIME/frps$n.toml" <<CFG
bindPort = 7000
vhostHTTPPort = 8080
auth.token = "$TOKEN"
CFG
done
cat > "$E2E_RUNTIME/frpc1.toml" <<CFG
serverAddr = "frps1"
serverPort = 7000
auth.token = "$TOKEN"
loginFailExit = false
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
cat > "$E2E_RUNTIME/frpc2.toml" <<CFG
serverAddr = "frps2"
serverPort = 7000
auth.token = "$TOKEN"
loginFailExit = false
[[proxies]]
name = "tcp2"
type = "tcp"
localIP = "target"
localPort = 9001
remotePort = 10001
CFG
cat > "$E2E_RUNTIME/frpc3.toml" <<CFG
serverAddr = "frps1"
serverPort = 7000
auth.token = "$TOKEN"
loginFailExit = false
[[proxies]]
name = "tcp3"
type = "tcp"
localIP = "target"
localPort = 9001
remotePort = 10003
CFG
cat > "$E2E_RUNTIME/bad.toml" <<CFG
serverAddr = "frps2"
serverPort = 7000
auth.token = "$BAD_TOKEN"
loginFailExit = true
CFG
unset TOKEN BAD_TOKEN
probe() { dc exec -T target python /probe.py "$@"; }
wait_probe() { local i; for i in {1..45}; do if probe "$@" >/dev/null 2>&1; then return 0; fi; sleep 1; done; echo "FAIL: probe $*" >&2; return 1; }
assert_closed() {
  local i status
  for i in {1..15}; do
    if probe closed "$@"; then return 0; else status=$?; fi
    if ((status != 1)); then echo "FAIL: closed probe environment error ($status)" >&2; return 1; fi
    sleep 1
  done
  echo "FAIL: still reachable $*" >&2; return 1
}
timeout --kill-after=5s 120s docker buildx build --resource cpu-quota=50000 --resource memory=128m --tag zfrp-e2e-frp:0.72.1 --load .
dc up -d --no-build
wait_probe tcp frps1 10001; wait_probe udp frps1 10002; wait_probe http frps1 8080; wait_probe tcp frps2 10001; wait_probe tcp frps1 10003
echo 'PASS baseline TCP UDP HTTP and all five nodes'
# Docker PID and container identity must remain unchanged over the interruption.
client=$(dc ps -q frpc1)
before=$(timeout 10 docker inspect -f '{{.Id}} {{.State.Pid}} {{.State.StartedAt}}' "$client")
server=$(dc ps -q frps1)
dc stop frps1
[[ $(timeout 10 docker inspect -f '{{.State.Running}}' "$server") == false ]] || { echo 'FAIL: frps did not stop' >&2; exit 1; }
# Server is stopped: Docker confirms the process is down and network traffic must fail.
if probe tcp frps1 10001 >/dev/null 2>&1; then echo 'FAIL: traffic still flowing during outage' >&2; exit 1; fi
[[ $(timeout 10 docker inspect -f '{{.Id}} {{.State.Pid}} {{.State.StartedAt}}' "$client") == "$before" ]] || { echo 'FAIL: client changed during outage' >&2; exit 1; }
dc start frps1
wait_probe tcp frps1 10001; wait_probe udp frps1 10002; wait_probe http frps1 8080; wait_probe tcp frps1 10003
[[ $(timeout 10 docker inspect -f '{{.Id}} {{.State.Pid}} {{.State.StartedAt}}' "$client") == "$before" ]] || { echo 'FAIL: client restarted' >&2; exit 1; }
echo 'PASS frps outage and same frpc reconnect'
cat >> "$E2E_RUNTIME/frpc1.toml" <<CFG
[[proxies]]
name = "hot"
type = "tcp"
localIP = "target"
localPort = 9001
remotePort = 10004
CFG
dc exec -T frpc1 frpc reload -c /config/frpc1.toml
wait_probe tcp frps1 10004
echo 'PASS hot add'
head -n -6 "$E2E_RUNTIME/frpc1.toml" > "$E2E_RUNTIME/frpc1.tmp" && mv "$E2E_RUNTIME/frpc1.tmp" "$E2E_RUNTIME/frpc1.toml"
dc exec -T frpc1 frpc reload -c /config/frpc1.toml
assert_closed frps1 10004; wait_probe tcp frps1 10001; wait_probe tcp frps1 10003
echo 'PASS hot delete'
wait_probe other target 9004

cat >> "$E2E_RUNTIME/frpc3.toml" <<CFG
[[proxies]]
name = "conflict"
type = "tcp"
localIP = "target"
localPort = 9004
remotePort = 10001
CFG
dc restart frpc3
found=0
for i in {1..30}; do
  dc logs --no-color frpc3 > "$ARTIFACTS/conflict.log" 2>&1
  if grep -E '\[conflict\] start error: port already used' "$ARTIFACTS/conflict.log" >/dev/null; then found=1; break; fi
  sleep 1
done
[[ $found == 1 ]] || { echo 'FAIL: conflict rejection absent' >&2; exit 1; }
wait_probe tcp frps1 10001; wait_probe tcp frps1 10003
echo 'PASS port conflict rejected with original ownership'
# Positive control validates the configuration and the already working authenticated tunnel.
dc exec -T frpc2 frpc verify -c /config/frpc2.toml > "$ARTIFACTS/verify-good.log" 2>&1
wait_probe tcp frps2 10001
set +e
dc run --rm --no-deps frpc2 frpc -c /config/bad.toml > "$ARTIFACTS/bad-token.log" 2>&1
status=$?
set -e
[[ $status != 0 && $status != 124 && $status != 137 ]] || { echo "FAIL: bad token exited $status" >&2; exit 1; }
grep -F "login to the server failed: token in login doesn't match token from configuration" "$ARTIFACTS/bad-token.log" >/dev/null || { echo 'FAIL: exact auth rejection absent' >&2; exit 1; }
echo 'PASS invalid token rejected'
printf 'serverPort = "not-a-number"\n' > "$E2E_RUNTIME/invalid.toml"
set +e
dc exec -T frpc2 frpc verify -c /config/invalid.toml > "$ARTIFACTS/verify.log" 2>&1
status=$?
set -e
[[ $status != 0 && $status != 124 && $status != 137 ]] || { echo "FAIL: invalid verify exited $status" >&2; exit 1; }
grep -F 'field "ClientCommonConfig.serverPort": cannot unmarshal string into int' "$ARTIFACTS/verify.log" >/dev/null || { echo 'FAIL: expected type error absent' >&2; exit 1; }
echo 'PASS invalid configuration rejected by verify'
