#!/usr/bin/env bash
# 由 steps.sh 在归属和资源名已核对后调用。只向本任务的面板发送请求。
set -euo pipefail
src=$1 prefix=$2 owner=$3 port=$4 image=$5 old=${6:-}
work=$src/install-smoke
umask 077
mkdir -p "$work/panel" "$work/agent"
cd "$work"
panel_file=$work/panel/docker-compose.yml
agent_file=$work/agent/docker-compose.agent.yml
cp "$src/deploy/docker-compose.yml" "$panel_file"
export ZFRP_TEST_OWNER=$owner ZFRP_TEST_PORT=$port ZFRP_TEST_IMAGE=${old:-$image}
export ZFRP_TEST_AGENT_IMAGE=${old:-$image}
export ZFRP_PANEL_URL=http://127.0.0.1:$port

# 两份发布文件可单独解析，不依赖宿主的环境变量或 .env。
for file in "$panel_file" "$src/deploy/docker-compose.agent.yml"; do
  if grep -qF '${' "$file"; then echo '发布文件不应包含变量占位' >&2; exit 1; fi
  docker compose --env-file /dev/null -f "$file" config --quiet
done
# 模拟从空目录安装，只编辑单文件中的 image；测试覆盖在目录外提供独立的端口、限额与归属标签。
sed -i "s|^    image: .*|    image: $ZFRP_TEST_IMAGE|" "$panel_file"
[ "$(docker compose --env-file /dev/null -f "$panel_file" config --images)" = "$ZFRP_TEST_IMAGE" ]
cat > agent.test.yaml <<'YAML'
services:
  agent:
    image: ${ZFRP_TEST_AGENT_IMAGE:?}
    cpus: 0.75
    mem_limit: 1g
    labels:
      zfrp.owner: ${ZFRP_TEST_OWNER:?}
volumes:
  agent:
    labels:
      zfrp.owner: ${ZFRP_TEST_OWNER:?}
YAML
panel() { docker compose --env-file /dev/null -p "$prefix" -f "$panel_file" -f "$src/deploy/test/compose.test.yaml" "$@"; }
agent() { docker compose --env-file /dev/null -p "$prefix" -f "$agent_file" -f "$work/agent.test.yaml" "$@"; }
api() { curl -fsS --max-time 8 "$@"; }
ready() {
  local service=$1
  for _ in $(seq 45); do
    if [ "$(docker inspect -f '{{.State.Health.Status}}' "$prefix-$service-1")" = healthy ]; then return; fi
    sleep 1
  done
  echo "$service 未就绪" >&2; return 1
}
field() { python3 -c 'import json,sys; print(json.load(sys.stdin)[sys.argv[1]])' "$1"; }
base=$ZFRP_PANEL_URL/api/v1
admin_password=$(openssl rand -hex 16)
login() {
  api -c cookies -H 'Content-Type: application/json' -d "{\"username\":\"install-smoke\",\"password\":\"$admin_password\"}" "$base/auth/login" >/dev/null
}
panel up -d --no-build --pull never panel
ready panel
ZFRP_SETUP_TOKEN=$(docker logs "$prefix-panel-1" 2>&1 | sed -n 's/.*请使用此一次性初始化码创建管理员： *//p' | tail -n 1)
[ -n "$ZFRP_SETUP_TOKEN" ]
api -H 'Content-Type: application/json' -d "{\"setup_token\":\"$ZFRP_SETUP_TOKEN\",\"username\":\"install-smoke\",\"password\":\"$admin_password\"}" "$base/auth/setup" >/dev/null
login
echo 'Compose 单文件启动、空卷健康和用日志初始化码建立管理员：通过'

verify_install() {
  # 用面板实际提供的 shell 和 Linux 程序安装到隔离的目录，不注册宿主服务。
  api "$base/agent/install.sh" > install.sh
  code=$(api -b cookies -H 'Content-Type: application/json' -d '{"node_name":"o5-shell","role":"frpc"}' "$base/enrollments" | field code)
  printf '%s\n' "$code" > enroll-code
  DESTDIR=$work/root timeout 20 sh install.sh --panel "$ZFRP_PANEL_URL" --allow-insecure --code-file enroll-code
  rm -f enroll-code
  # 只运行静态单元校验。不启动 PID 1 容器，也不与宿主 systemd 管理器通信。
  if command -v systemd-analyze >/dev/null && [ -d /usr/lib/systemd/system ]; then
    mkdir -p root/usr/lib/systemd
    cp -a /usr/lib/systemd/system root/usr/lib/systemd/
    timeout 15 systemd-analyze --root="$work/root" --man=no --generators=no --recursive-errors=no verify "$work/root/etc/systemd/system/zfrp-agent.service"
    echo 'systemd-analyze verify: 通过'
  else
    echo 'systemd-analyze verify: 未运行（服务器无相应工具或单元库）'
  fi
}

# 从空卷接入真正的节点；移除注册码并重建后须用原节点凭证上线。
enrollment=$(api -b cookies -H 'Content-Type: application/json' -d '{"node_name":"o5-compose","role":"frpc","allow_insecure":true}' "$base/enrollments")
if [ -z "$old" ]; then
  field compose <<<"$enrollment" > "$agent_file"
  if grep -qF '${' "$agent_file"; then echo '面板返回的 Compose 不应依赖变量占位' >&2; exit 1; fi
else
  # 旧版面板的示例依赖 .env；旧镜像升级场景仍使用正式模板，并直接写入测试地址和注册码。
  code=$(field code <<<"$enrollment")
  sed -e "s|^      ZFRP_PANEL_URL: .*|      ZFRP_PANEL_URL: \"$ZFRP_PANEL_URL\"|" \
      -e "s|^      ZFRP_ENROLL_CODE: .*|      ZFRP_ENROLL_CODE: \"$code\"|" \
      -e 's|^      ZFRP_ALLOW_INSECURE: .*|      ZFRP_ALLOW_INSECURE: "true"|' \
      "$src/deploy/docker-compose.agent.yml" > "$agent_file"
fi
unset enrollment code
agent up -d --no-build --pull never agent
ready agent
node_online() {
  for _ in $(seq 25); do
    nodes=$(api -b cookies "$base/nodes")
    id=$(python3 -c 'import json,sys; print(next((n["id"] for n in json.load(sys.stdin)["items"] if n["name"] == "o5-compose" and n["online"]), ""))' <<<"$nodes")
    if [ -n "$id" ]; then printf '%s\n' "$id"; return; fi
    sleep 1
  done
  echo 'agent 未在线' >&2; return 1
}
node=$(node_online)
identity_sha() { agent exec -T agent sha256sum /var/lib/zfrp-agent/identity.json; }
identity=$(identity_sha)
sed -i '/^      ZFRP_ENROLL_CODE:/d' "$agent_file"
agent up -d --no-deps --no-build --pull never --force-recreate agent
ready agent
[ "$(node_online)" = "$node" ] && [ "$(identity_sha)" = "$identity" ]
echo 'Compose 空卷接入和移除注册码后重建：通过'
[ -n "$old" ] || verify_install

if [ -n "$old" ]; then
  export ZFRP_TEST_IMAGE=$image
  panel up -d --no-deps --no-build --pull never panel
  ready panel
  login
  verify_install
  [ "$(node_online)" = "$node" ]
  panel logs --no-color panel | grep -E '"migrations_applied":[1-9]'
  backup_ready() {
    api -b cookies "$base/backups" | python3 -c 'import json,sys; sys.exit(not any(b["trigger"] == "pre_migration" and b["status"] == "succeeded" for b in json.load(sys.stdin)["items"]))'
  }
  for _ in $(seq 15); do backup_ready && break; sleep 1; done
  backup_ready
  echo '升级后管理员、节点凭证、迁移前自动备份：通过'
  export ZFRP_TEST_IMAGE=$old
  panel up -d --no-deps --no-build --pull never panel
  for _ in $(seq 10); do
    if panel logs --no-color panel | grep -q '数据库包含未知迁移'; then
      echo '旧镜像拒绝启动已迁移的数据库：通过'
      exit 0
    fi
    sleep 1
  done
  echo '未看到旧镜像明确拒绝启动' >&2; exit 1
fi
