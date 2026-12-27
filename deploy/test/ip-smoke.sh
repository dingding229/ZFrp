#!/usr/bin/env bash
# 在归属已核对的独立 Docker 网桥验证 HTTP，不在宿主的外部接口发布端口。
set -euo pipefail
src=$1 prefix=$2 owner=$3 port=$4 work=$5 image=$6
umask 077
net=$prefix-ip-net
browser_image=mcr.microsoft.com/playwright:v1.53.2-noble
cd "$work"
export ZFRP_TEST_OWNER=$owner ZFRP_TEST_PORT=$port ZFRP_TEST_PANEL_NAME=$prefix-panel-1
cp "$src/deploy/docker-compose.yml" .
docker compose --env-file /dev/null -f docker-compose.yml config --format json | python3 -c '
import json, sys
port, = json.load(sys.stdin)["services"]["zfrp"]["ports"]
assert str(port["published"]) == "8080" and port["target"] == 8080 and port.get("host_ip", "0.0.0.0") == "0.0.0.0"'
docker network create --label "zfrp.owner=$owner" "$net" >/dev/null
addr=$(docker network inspect -f '{{range .IPAM.Config}}{{println .Gateway}}{{end}}' "$net")
python3 -c 'import ipaddress,sys; ip=ipaddress.IPv4Address(sys.argv[1]); assert any(ip in ipaddress.ip_network(n) for n in ["10.0.0.0/8","172.16.0.0/12","192.168.0.0/16"])' "$addr"
cat > ip.test.yaml <<YAML
services:
  zfrp:
    image: $image
    ports: !override ["$addr:$port:8080"]
networks:
  default:
    external: true
    name: $net
    labels: !reset null
YAML
panel() { docker compose --env-file /dev/null -p "$prefix" -f docker-compose.yml -f "$src/deploy/test/compose.test.yaml" -f ip.test.yaml "$@"; }
export ZFRP_IP_TEST_URL=http://$addr:$port
panel up -d --pull never zfrp
[ "$(docker port "$prefix-panel-1" 8080/tcp)" = "$addr:$port" ]
for _ in $(seq 45); do
  if curl --max-time 3 -fsS "$ZFRP_IP_TEST_URL/readyz" >/dev/null 2>&1; then break; fi
  sleep 1
done
curl --max-time 3 -fsS "$ZFRP_IP_TEST_URL/readyz" >/dev/null
docker logs "$prefix-panel-1" 2>&1 | sed -n 's/.*请使用此一次性初始化码创建管理员： *//p' | tail -n1 > setup
[ -s setup ]
# 使用真实 Chromium；1.0.1 的设备示例使用 ./agent-data，保留其绑定，只覆盖镜像、容器名和限额。
cat > agent.test.yaml <<YAML
services:
  agent:
    container_name: $prefix-agent-1
    cpus: 0.35
    mem_limit: 512m
    labels:
      zfrp.owner: $owner
    image: $image
YAML
agent() { docker compose --env-file /dev/null -p "$prefix" -f docker-compose.agent.yml -f agent.test.yaml "$@"; }
docker run --rm --name "$prefix-ip-browser" --label "zfrp.owner=$owner" --network "$net" \
  --cpus 0.8 --memory 1g --memory-swap 1g --shm-size 256m \
  -e ZFRP_IP_TEST_URL -v "$work:/work" -v "$src/deploy/test/ip-browser.cjs:/ip-browser.cjs:ro" \
  "$browser_image" bash -ec 'cd /tmp; timeout 90 npm install --no-save --no-audit --no-fund playwright@1.53.2 >/dev/null; NODE_PATH=/tmp/node_modules timeout 120 node /ip-browser.cjs' > browser.log 2>&1 &
browser=$!
for _ in $(seq 130); do
  [ ! -s docker-compose.agent.yml ] || break
  if ! kill -0 "$browser" 2>/dev/null; then cat browser.log; wait "$browser"; exit 1; fi
  sleep 1
done
[ -s docker-compose.agent.yml ] || { cat browser.log; exit 1; }
agent up -d --pull never agent
[ "$(docker inspect --format '{{range .Mounts}}{{if eq .Destination "/var/lib/zfrp-agent"}}{{.Source}}{{end}}{{end}}' "$prefix-agent-1")" = "$work/agent-data" ]
rc=0; wait "$browser" || rc=$?
cat browser.log
if [ "$rc" -eq 0 ]; then
  [ "$(stat -c '%u:%g:%a' "$work/agent-data")" = 10001:10001:700 ]
fi
exit "$rc"
