#!/usr/bin/env bash
set -Eeuo pipefail
root=$1 commit=$2
[[ -f $root/.zfrp-test-root && ! -L $root/.build.lock && $commit =~ ^[a-f0-9]{40}$ ]] || exit 2
dir=$root/trial
owner=t3-trial-acceptance
builder=zfrp-trial-builder
[[ ! -e $dir ]] || { echo 'Trial directory already exists; refusing to overwrite' >&2; exit 1; }
for object in 'container zfrp-trial-panel-1' 'container zfrp-trial-panel-init-1' 'network zfrp-trial_default' 'volume zfrp-trial_data' 'image zfrp-trial:local'; do
  read -r type name <<< "$object"
  if timeout 10 docker "$type" inspect "$name" >/dev/null 2>&1; then echo "Trial resource already exists: $type" >&2; exit 1; fi
done
if timeout 10 docker buildx inspect "$builder" >/dev/null 2>&1; then echo 'Trial builder already exists' >&2; exit 1; fi
# This check covers our known long-lived test containers; never touch other projects.
for name in zfrp-t3-doc-panel-1 zfrp-t3-frps-agent-1 zfrp-t3-frpc-agent-1 zfrp-t3-script zfrp-t3-target zfrp-t3-proxy zfrp-t3-browser; do
  state=$(timeout 10 docker inspect -f '{{.State.Running}}' "$name" 2>/dev/null || true)
  [[ $state != true ]] || { echo "T3 container still running: $name" >&2; exit 1; }
done
mkdir -m 700 "$dir"; printf '%s\n' "$owner" > "$dir/.owner"
timeout 120 git clone https://github.com/dingding229/ZFrp.git "$dir/source"
git -C "$dir/source" checkout --detach "$commit"
cd "$dir/source/deploy"
port=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()')

cat > "$dir/limits.yaml" <<YAML
services:
  panel:
    image: zfrp-trial:local
    ports: !override
      - "127.0.0.1:$port:8080"
    volumes: !override ["$dir/panel-data:/data"]
    cpus: 0.5
    mem_limit: 512m
    labels:
      zfrp.trial.owner: $owner
  panel-init:
    image: zfrp-trial:local
    volumes: !override ["$dir/panel-data:/data"]
    cpus: 0.25
    mem_limit: 128m
    labels:
      zfrp.trial.owner: $owner
networks:
  default:
    labels:
      zfrp.trial.owner: $owner
YAML
compose() { timeout 180 docker compose --env-file /dev/null -p zfrp-trial -f docker-compose.yml -f "$dir/limits.yaml" "$@"; }
exec 9>>"$root/.build.lock" 8>>/run/lock/zfrp-test/build.lock
flock -w 1800 9; flock -w 1800 8
timeout 60 docker buildx create --name "$builder" --driver docker-container --driver-opt memory=3g --driver-opt memory-swap=3g --driver-opt cpu-period=100000 --driver-opt cpu-quota=200000 >/dev/null
trap 'timeout 60 docker buildx rm "$builder" >/dev/null 2>&1 || true' EXIT
timeout 1800 docker buildx build --builder "$builder" --load --label "zfrp.trial.owner=$owner" \
  -t zfrp-trial:local -f "$dir/source/deploy/Dockerfile" "$dir/source"
timeout 60 docker buildx rm "$builder" >/dev/null
trap - EXIT
flock -u 8; flock -u 9
compose up -d --no-build --pull never
ready() {
  for _ in $(seq 1 90); do
    health=$(timeout 10 docker inspect -f '{{.State.Health.Status}}' zfrp-trial-panel-1 2>/dev/null || true)
    if [[ $health == healthy ]] && curl -fsS --max-time 3 "http://127.0.0.1:$port/readyz" >/dev/null; then return; fi
    sleep 1
  done
  echo 'Trial health check failed' >&2; exit 1
}
ready
setup=$(curl -fsS --max-time 5 "http://127.0.0.1:$port/api/v1/auth/setup")
python3 -c 'import json,sys; assert json.loads(sys.argv[1])["initialized"] is False' "$setup"
timeout 60 docker restart -t 10 zfrp-trial-panel-1 >/dev/null
ready
setup=$(curl -fsS --max-time 5 "http://127.0.0.1:$port/api/v1/auth/setup")
python3 -c 'import json,sys; assert json.loads(sys.argv[1])["initialized"] is False' "$setup"
printf 'PASS: trial healthy after restart and uninitialized\nTRIAL_PORT=%s\n' "$port"
