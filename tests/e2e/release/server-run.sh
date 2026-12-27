#!/usr/bin/env bash
set -Eeuo pipefail
root=$1 action=$2 commit=$3
[[ -f $root/.zfrp-test-root && ! -L $root/.build.lock && $commit =~ ^[a-f0-9]{40}$ ]] || exit 2
dir=$root/zfrp-t3-doc-install
owner=t3-release-acceptance
project=zfrp-t3-doc
builder=zfrp-t3-doc-builder
check_dir() { [[ -d $dir && ! -L $dir && -f $dir/.owner && $(cat "$dir/.owner") == "$owner" ]] || { echo 'Directory ownership mismatch' >&2; exit 1; }; }
compose() { timeout 180 docker compose --env-file /dev/null -p "$project" -f docker-compose.yml -f "$dir/limits.yaml" "$@"; }
case $action in
install)
  [[ ! -e $dir ]] || { echo 'Install directory already exists' >&2; exit 1; }
  timeout 10 docker buildx inspect "$builder" >/dev/null 2>&1 && { echo 'Builder already exists' >&2; exit 1; }
  mkdir -m 700 "$dir"; echo "$owner" > "$dir/.owner"
  # Install from a clean checkout of the requested source, as described in docs/install.md.
  timeout 120 git clone https://github.com/dingding229/ZFrp.git "$dir/source"
  git -C "$dir/source" checkout --detach "$commit"
  cd "$dir/source/deploy"
  port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')
  printf '%s\n' "$port" > "$dir/port"
  cat > "$dir/limits.yaml" <<YAML
services:
  panel:
    image: zfrp-t3-doc:local
    ports: !override
      - "127.0.0.1:$port:8080"
    volumes: !override ["$dir/panel-data:/data"]
    cpus: 0.5
    mem_limit: 512m
    labels:
      zfrp.t3.owner: $owner
  panel-init:
    image: zfrp-t3-doc:local
    volumes: !override ["$dir/panel-data:/data"]
    cpus: 0.25
    mem_limit: 128m
    labels:
      zfrp.t3.owner: $owner
networks:
  default:
    labels:
      zfrp.t3.owner: $owner
YAML
  # Build resources follow the shared lock protocol; the builder is task-specific.
  exec 9>>"$root/.build.lock" 8>>/run/lock/zfrp-test/build.lock
  flock -w 1800 9; flock -w 1800 8
  timeout 60 docker buildx create --name "$builder" --driver docker-container --driver-opt memory=3g --driver-opt memory-swap=3g --driver-opt cpu-period=100000 --driver-opt cpu-quota=200000 >/dev/null
  trap 'timeout 60 docker buildx rm "$builder" >/dev/null 2>&1 || true' EXIT
  timeout 1800 docker buildx build --builder "$builder" --load --label "zfrp.t3.owner=$owner" \
    -t zfrp-t3-doc:local -f "$dir/source/deploy/Dockerfile" "$dir/source"
  timeout 60 docker buildx rm "$builder" >/dev/null
  trap - EXIT
  flock -u 8; flock -u 9
  compose up -d --no-build --pull never
  [[ $(timeout 10 docker port "$project-panel-1" 8080/tcp) == "127.0.0.1:$port" ]]
  compose ps
  # Setup token and credentials stay exclusively on the remote host.
  for _ in $(seq 1 60); do
    if curl -fsS --max-time 3 "http://127.0.0.1:$port/" > "$dir/index.html"; then
      compose logs --tail 50 panel > "$dir/panel.log"
      echo 'PASS: documented install served the home page'; exit 0
    fi
    sleep 1
  done
  echo 'FAIL: documented install did not serve the home page' >&2; exit 1
  ;;
setup)
  check_dir; cd "$dir/source/deploy"
  port=$(cat "$dir/port")
  code=$(sed -n 's/.*请使用此一次性初始化码创建管理员： *//p' "$dir/panel.log" | tail -1)
  [[ -n $code ]] || { echo 'FAIL: initialization code not found in panel log'; exit 1; }
  password=$(openssl rand -hex 24)
  printf '%s' "$password" > "$dir/password"; chmod 600 "$dir/password"
  body=$(python3 -c 'import json,sys; print(json.dumps(dict(setup_token=sys.argv[1],username="release-admin",password=sys.argv[2])))' "$code" "$password")
  result=$(curl -sS --max-time 10 -o "$dir/setup-response" -w '%{http_code}' -c "$dir/cookies" -H 'Content-Type: application/json' -d "$body" "http://127.0.0.1:$port/api/v1/auth/setup")
  [[ $result == 201 ]] || { echo "FAIL: setup returned HTTP $result"; exit 1; }
  echo 'PASS: initialized administrator using generated log code'
  ;;
security|security-selftest)
  check_dir; cd "$dir/source/deploy"
  port=$(cat "$dir/port")
  [[ -f $dir/cookies ]] || { echo 'Run setup first'; exit 1; }
  password=$(cat "$dir/password")
  body=$(python3 -c 'import json,sys; print(json.dumps(dict(username="release-admin",password=sys.argv[1])))' "$password")
  result=$(curl -sS --max-time 10 -o /dev/null -w '%{http_code}' -c "$dir/cookies" -H 'Content-Type: application/json' -d "$body" "http://127.0.0.1:$port/api/v1/auth/login")
  [[ $result == 200 ]] || { echo "Login returned HTTP $result"; exit 1; }
  # A cross-site authenticated write must be rejected without revoking the session.
  result=$(curl -sS --max-time 10 -o /dev/null -w '%{http_code}' -b "$dir/cookies" -H 'Origin: https://attacker.invalid' -X POST "http://127.0.0.1:$port/api/v1/auth/logout")
  [[ $result == 403 ]] || { echo "Cross-site logout returned HTTP $result"; exit 1; }
  result=$(curl -sS --max-time 10 -o /dev/null -w '%{http_code}' -b "$dir/cookies" "http://127.0.0.1:$port/api/v1/auth/me")
  [[ $result == 200 ]] || { echo "Session after cross-site request returned HTTP $result"; exit 1; }
  echo 'PASS: cross-site logout blocked; session remained active'
  # Revoke an actual session, then compare it with an absent session.
  result=$(curl -sS --max-time 10 -o /dev/null -w '%{http_code}' -b "$dir/cookies" -X POST "http://127.0.0.1:$port/api/v1/auth/logout")
  [[ $result == 204 ]] || { echo "Logout returned HTTP $result"; exit 1; }
  python3 - "$dir/source/api/openapi.yaml" "$port" "$dir/cookies" "$dir/security-private.txt" "$action" <<'PYCODE'
import http.client, pathlib, re, sys
spec, port, cookiefile, report, mode = sys.argv[1:]
port = int(port)
ops = []
path = method = access = None
for line in pathlib.Path(spec).read_text().splitlines():
    p = re.match(r'^  (/[^:]+):$', line)
    m = re.match(r'^    (get|post|put|patch|delete):$', line)
    a = re.match(r'^      x-access: (\S+)', line)
    if p: path = p.group(1)
    if m: method = m.group(1).upper()
    if a and path and method: ops.append((method,path,a.group(1))); method = None
cookie = '; '.join(f'{a[-2]}={a[-1]}' for ln in pathlib.Path(cookiefile).read_text().splitlines() if ln and (not ln.startswith('#') or ln.startswith('#HttpOnly_')) and len(a := ln.split('\t')) >= 7)
if not cookie: raise SystemExit('No session cookie captured; refusing revoked-session test')
counts = {k: 0 for k in ('admin','attempts','denied','unexpected','error')}
with open(report,'w') as out:
  for method,path,access in ops:
    if access != 'admin': continue
    counts['admin'] += 1
    url = '/api/v1' + re.sub(r'\{[^}]+\}', 'nonexistent', path)
    for label, value in [('anonymous',''), ('revoked', cookie)]:
      counts['attempts'] += 1
      try:
        conn = http.client.HTTPConnection('127.0.0.1', port, timeout=4)
        headers = {'Content-Type':'application/json'}
        if value: headers['Cookie'] = value
        conn.request(method,url,body='{}' if method not in ('GET','HEAD') else None,headers=headers)
        response = conn.getresponse(); status = response.status; response.read(); conn.close()
        if status in ((499,) if mode == 'security-selftest' else (401,403)): counts['denied'] += 1
        else: counts['unexpected'] += 1; out.write(f'{label} {method} {path} -> {status}\n')
      except Exception as e:
        counts['error'] += 1; out.write(f'{label} {method} {path}: {type(e).__name__}\n')
print('Admin operations: {admin}; requests: {attempts}; 401/403: {denied}; other: {unexpected}; errors: {error}'.format(**counts))
if not counts['admin'] or counts['unexpected'] or counts['error']:
  raise SystemExit(1)
PYCODE
  ;;
agents|traffic|restore|verify|uninstall)
  check_dir
  [[ -f "$dir/suite/flow.py" && -f "$dir/suite/target.py" ]] || { echo 'Run push first' >&2; exit 1; }
  T3_DIR="$dir" timeout 1200 python3 "$dir/suite/flow.py" "$action"
  ;;
proxy-prepare|proxy-nginx|proxy-caddy|proxy-down)
  check_dir
  T3_DIR="$dir" timeout 1200 python3 "$dir/suite/proxy.py" "${action#proxy-}"
  ;;
audit-matrix|audit-enroll-prepare|audit-enroll-expired|audit-credentials|audit-revoked|audit-expired-session|audit-cross-device|audit-inputs|audit-browser-input|audit-secrets|audit-login-rate)
  check_dir
  T3_DIR="$dir" timeout 1200 python3 "$dir/suite/security_audit.py" "${action#audit-}"
  ;;
assertion-selftest)
  check_dir
  T3_DIR="$dir" timeout 120 python3 "$dir/suite/assertion_selftest.py"
  ;;
audit-resume)
  check_dir
  for name in zfrp-t3-doc-panel-1 zfrp-t3-frps-agent-1 zfrp-t3-frpc-agent-1 zfrp-t3-script zfrp-t3-target; do
    [[ $(timeout 10 docker inspect -f '{{index .Config.Labels "zfrp.t3.owner"}}' "$name") == "$owner" ]] || { echo 'Container owner mismatch' >&2; exit 1; }
    timeout 30 docker start "$name" >/dev/null
  done
  ;;
audit-units)
  check_dir
  for name in zfrp-t3-doc-panel-1 zfrp-t3-frps-agent-1 zfrp-t3-frpc-agent-1 zfrp-t3-script zfrp-t3-target; do
    if timeout 10 docker container inspect "$name" >/dev/null 2>&1; then
      [[ $(timeout 10 docker inspect -f '{{index .Config.Labels "zfrp.t3.owner"}}' "$name") == "$owner" ]] || { echo 'Container owner mismatch' >&2; exit 1; }
      timeout 45 docker stop -t 10 "$name" >/dev/null
    fi
  done
  if timeout 10 docker container inspect zfrp-t3-unit >/dev/null 2>&1; then echo 'Unit test container already exists' >&2; exit 1; fi
  exec 9>>"$root/.build.lock" 8>>/run/lock/zfrp-test/build.lock
  flock -w 1200 9; flock -w 1200 8
  unit_cleanup() {
    if timeout 10 docker container inspect zfrp-t3-unit >/dev/null 2>&1; then
      [[ $(timeout 10 docker inspect -f '{{index .Config.Labels "zfrp.t3.owner"}}' zfrp-t3-unit) == "$owner" ]] || return 1
      timeout 30 docker rm -f zfrp-t3-unit >/dev/null || true
    fi
  }
  trap unit_cleanup EXIT
  timeout 1500 docker run --rm --name zfrp-t3-unit --label "zfrp.t3.owner=$owner" --network zfrp-t3-doc_default --cpus 0.75 --memory 1g --memory-swap 1g \
    -e CGO_ENABLED=0 -e GOMAXPROCS=1 -e GOCACHE=/tmp/go-build -e GOMODCACHE=/tmp/go-mod \
    -v "$dir/source/backend:/src:ro" -w /src golang:1.27-alpine sh -euc '
      go test -count=1 -p 1 -parallel 1 -timeout 10m -v ./internal/alert -run "^(TestPrivateTargets|TestSMTPAddressPolicy)$"
      go test -count=1 -p 1 -parallel 1 -timeout 10m -v ./internal/backup -run "^(TestUploadOrderAndStallDoNotHoldBackupGate|TestRestoreAuthorizationAndWarning|TestRejectInvalidBeforeSafetyCopy)$"
      go test -count=1 -p 1 -parallel 1 -timeout 10m -v ./internal/agent/frpbin -run "^(TestExtractLimits|TestEnsureRejectsUnsafeInput)$"
    '
  trap - EXIT
  unit_cleanup
  ;;
status)
  check_dir; cd "$dir/source/deploy"; compose ps
  ;;
clean)
  check_dir; cd "$dir/source/deploy"
  for name in zfrp-t3-frps-agent-init-1 zfrp-t3-frpc-agent-init-1 zfrp-t3-frps-agent-1 zfrp-t3-frpc-agent-1 zfrp-t3-script zfrp-t3-target zfrp-t3-proxy zfrp-t3-browser zfrp-t3-unit; do
    if timeout 10 docker container inspect "$name" >/dev/null 2>&1; then
      [[ $(timeout 10 docker inspect -f '{{index .Config.Labels "zfrp.t3.owner"}}' "$name") == "$owner" ]] || { echo "Container owner mismatch" >&2; exit 1; }
      timeout 45 docker rm -f "$name" >/dev/null
    fi
  done
  # Compose removes only this verified project, after verifying all matching resources.
  for type in container network volume; do
    case $type in container) ids=$(timeout 10 docker ps -aq --filter "label=com.docker.compose.project=$project");; network) ids=$(timeout 10 docker network ls -q --filter "label=com.docker.compose.project=$project");; volume) ids=$(timeout 10 docker volume ls -q --filter "label=com.docker.compose.project=$project");; esac
    for id in $ids; do
      got=$(timeout 10 docker "$type" inspect -f '{{index .Labels "zfrp.t3.owner"}}' "$id" 2>/dev/null || true)
      [[ $type != container ]] || got=$(timeout 10 docker inspect -f '{{index .Config.Labels "zfrp.t3.owner"}}' "$id")
      [[ $got == "$owner" ]] || { echo "Refusing cleanup: $type owner mismatch" >&2; exit 1; }
    done
  done
  compose down -v --remove-orphans
  for name in zfrp-t3-script-data; do
    if timeout 10 docker volume inspect "$name" >/dev/null 2>&1; then
      [[ $(timeout 10 docker volume inspect -f '{{index .Labels "zfrp.t3.owner"}}' "$name") == "$owner" ]] || { echo "Volume owner mismatch" >&2; exit 1; }
      timeout 30 docker volume rm "$name" >/dev/null
    fi
  done
  if timeout 10 docker network inspect zfrp-t3-proxy-net >/dev/null 2>&1; then
    [[ $(timeout 10 docker network inspect -f '{{index .Labels "zfrp.t3.owner"}}' zfrp-t3-proxy-net) == "$owner" ]] || { echo "Proxy network owner mismatch" >&2; exit 1; }
    timeout 30 docker network rm zfrp-t3-proxy-net >/dev/null
  fi
  image=zfrp-t3-doc:local
  if timeout 10 docker image inspect "$image" >/dev/null 2>&1; then
    [[ $(timeout 10 docker image inspect -f '{{index .Config.Labels "zfrp.t3.owner"}}' "$image") == "$owner" ]] || { echo "Image owner mismatch" >&2; exit 1; }
    timeout 30 docker image rm "$image" >/dev/null
  fi
  cd /; rm -rf --one-file-system -- "$dir"
  ;;
esac
