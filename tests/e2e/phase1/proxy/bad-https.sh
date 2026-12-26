#!/usr/bin/env bash
set -Eeuo pipefail
cd "$(dirname "$0")"
export COMPOSE_PROJECT_NAME="${COMPOSE_PROJECT_NAME}-badhttps"
D=(docker compose -f bad-https.yml)
cleanup() {
  rc=$?
  trap - EXIT
  timeout 60s "${D[@]}" down --volumes --remove-orphans || rc=1
  exit "$rc"
}
trap cleanup EXIT
timeout 60s "${D[@]}" up -d panel
id=$("${D[@]}" ps -aq panel)
[[ -n $id ]]
for _ in {1..30}; do
  state=$(docker inspect -f '{{.State.Status}}' "$id")
  [[ $state == exited ]] && break
  sleep 1
done
[[ $state == exited ]]
[[ $(docker inspect -f '{{.State.ExitCode}}' "$id") != 0 ]]
log=$("${D[@]}" logs --no-color panel 2>&1)
[[ $log == *ZFRP_TRUSTED_PROXIES* && $log == *HTTPS* ]]
network="${COMPOSE_PROJECT_NAME}_isolated"
gateways=$(docker network inspect -f '{{range .IPAM.Config}}{{if .Gateway}}{{.Gateway}}{{"\n"}}{{end}}{{end}}' "$network")
[[ $(printf '%s\n' "$gateways" | grep -c .) == 1 ]]
echo 'PASS: HTTPS without trusted proxy exits; network gateway is discoverable'
