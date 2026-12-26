#!/usr/bin/env bash
# Called only from the parent harness under its shared build lock.
set -Eeuo pipefail
cd "$(dirname "$0")"
export COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT_NAME}-proxy"
# Compose expands variables even for services not yet started.
export PROXY_IP=127.0.0.1
D=(docker compose -f compose.yml)
cleanup() {
  rc=$?
  trap - EXIT
  timeout 60s "${D[@]}" down --volumes --remove-orphans || rc=1
  for kind in container network volume; do
    if [[ $kind == container ]]; then
      found=$(docker ps -aq --filter "label=com.docker.compose.project=$COMPOSE_PROJECT_NAME") || rc=1
    else
      found=$(docker "$kind" ls -q --filter "label=com.docker.compose.project=$COMPOSE_PROJECT_NAME") || rc=1
    fi
    [[ -z ${found:-} ]] || { echo "FAIL: proxy $kind cleanup" >&2; rc=1; }
  done
  exit "$rc"
}
trap cleanup EXIT
# The Docker-assigned proxy address is fixed for the lifetime of this test.
timeout 90s "${D[@]}" up -d proxy
id=$("${D[@]}" ps -q proxy)
export PROXY_IP=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$id")
[[ $PROXY_IP =~ ^[0-9.]+$ ]] || exit 1
timeout 90s "${D[@]}" up -d panel client1 client2
id1=$("${D[@]}" ps -q client1)
id2=$("${D[@]}" ps -q client2)
ip1=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$id1")
ip2=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$id2")
[[ -n $ip1 && -n $ip2 && $ip1 != "$ip2" && $ip1 != "$PROXY_IP" && $ip2 != "$PROXY_IP" ]] || exit 1
timeout 120s "${D[@]}" exec -T -e E2E_SETUP_TOKEN="$E2E_SETUP_TOKEN" client1 python /tests/proxy/client.py setup
timeout 120s "${D[@]}" exec -T client1 python /tests/proxy/client.py blocked
timeout 120s "${D[@]}" exec -T client2 python /tests/proxy/client.py unblocked
timeout 30s "${D[@]}" exec -T client1 python /tests/proxy/client.py audit "$ip1" "$ip2"
timeout 120s "${D[@]}" exec -T -e E2E_BASE_URL=http://panel:8080/api/v1 client2 python /tests/proxy/client.py direct "$ip2"
echo 'PASS: container nginx isolates clients; forwarded and direct spoofed headers are ignored'
