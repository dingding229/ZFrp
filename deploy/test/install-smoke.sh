#!/usr/bin/env bash
# 由 steps.sh 在归属和资源名已核对后调用。只向本任务的面板发送请求。
set -euo pipefail
src=$1 prefix=$2 owner=$3 port=$4 image=$5 old=${6:-}
work=$7 mode=$8
umask 077
mkdir -p "$work/panel" "$work/agent"
cd "$work"
panel_file=$work/panel/docker-compose.yml
agent_file=$work/agent/docker-compose.agent.yml
cp "$src/deploy/docker-compose.yml" "$panel_file"
export ZFRP_TEST_OWNER=$owner ZFRP_TEST_PORT=$port ZFRP_TEST_IMAGE=${old:-$image}
export ZFRP_TEST_PANEL_NAME=$prefix-panel-1
export ZFRP_TEST_AGENT_IMAGE=${old:-$image} ZFRP_TEST_AGENT_NAME=$prefix-agent-1
export ZFRP_PANEL_URL=http://127.0.0.1:$port

# 两份发布文件可单独解析，不依赖宿主的环境变量或 .env。
for file in "$panel_file" "$src/deploy/docker-compose.agent.yml"; do
  if grep -qF '${' "$file"; then echo '发布文件不应包含变量占位' >&2; exit 1; fi
  docker compose --env-file /dev/null -f "$file" config --quiet
done
# 发行镜像用原文件；本地构建的镜像通过单独的测试叠加文件注入。
panel_files=(-f "$panel_file" -f "$src/deploy/test/compose.test.yaml")
if [ "$mode" != install-smoke-hub ]; then
  cat > panel.image.yaml <<'YAML'
services:
  zfrp:
    image: ${ZFRP_TEST_IMAGE:?}
YAML
  panel_files+=(-f "$work/panel.image.yaml")
  if [ -n "$old" ]; then
    # 旧面板镜像也不带健康检查。
    cat >> panel.image.yaml <<'YAML'
    healthcheck:
      test: [CMD, wget, -qO, /dev/null, "http://127.0.0.1:8080/readyz"]
      interval: 2s
YAML
  fi
fi
cat > agent.test.yaml <<'YAML'
services:
  agent:
    container_name: ${ZFRP_TEST_AGENT_NAME:?}
    image: ${ZFRP_TEST_AGENT_IMAGE:?}
    cpus: 0.5
    mem_limit: 768m
    labels:
      zfrp.owner: ${ZFRP_TEST_OWNER:?}
YAML
panel() { docker compose --env-file /dev/null -p "$prefix" "${panel_files[@]}" "$@"; }
agent() { docker compose --env-file /dev/null -p "$prefix" -f "$agent_file" -f "$work/agent.test.yaml" "$@"; }
assert_mode() { [ "$(stat -c '%u:%g:%a' "$1")" = 10001:10001:700 ]; }
verify_guard() {
  mkdir -m 0755 "$work/guard"
  printf 'unchanged\n' > "$work/guard/marker"
  before=$(stat -c '%u:%g:%a' "$work/guard")
  cat > "$work/guard.yaml" <<YAML
services:
  zfrp:
    volumes: !override ["$work/guard:/data"]
YAML
  if output=$(panel -f "$work/guard.yaml" run --rm -T --no-deps --name "$prefix-guard" zfrp 2>&1); then
    echo '镜像不应接管属主错误的非空目录' >&2; return 1
  fi
  grep -qF '目录非空且属主不是' <<<"$output"
  [ "$(stat -c '%u:%g:%a' "$work/guard")" = "$before" ]
  [ "$(cat "$work/guard/marker")" = unchanged ]
  echo '非空目录报错且内容和权限不变：通过'
}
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
if [ -z "$old" ]; then
  verify_guard
else
  # 旧版基线镜像没有内置初始化器；给它预置专用的旧目录。
  install -d -o 10001 -g 10001 -m 0700 "$work/panel/data" "$work/agent/agent-data"
fi
panel up -d --no-build --pull never zfrp
ready panel
assert_mode "$work/panel/data"
ZFRP_SETUP_TOKEN=$(docker logs "$prefix-panel-1" 2>&1 | sed -n 's/.*请使用此一次性初始化码创建管理员： *//p' | tail -n 1)
[ -n "$ZFRP_SETUP_TOKEN" ]
api -H 'Content-Type: application/json' -d "{\"setup_token\":\"$ZFRP_SETUP_TOKEN\",\"username\":\"install-smoke\",\"password\":\"$admin_password\"}" "$base/auth/setup" >/dev/null
login
echo 'Compose 单文件启动、空目录健康和用日志初始化码建立管理员：通过'

if [ -z "$old" ]; then
  panel restart zfrp
  ready panel
  login
  panel down
  panel up -d --no-build --pull never zfrp
  ready panel
  login
  assert_mode "$work/panel/data"
  echo '面板 restart 和 down/up 保留数据：通过'

  # 以已初始化的数据模拟旧命名卷，再执行安装指南的只读复制步骤。
  panel down
  legacy_volume=$(docker volume create --label "zfrp.owner=$owner" "$prefix-migration")
  migrate_tool() {
    docker run --rm --name "$prefix-migrate-tool" --label "zfrp.owner=$owner" --cpus 0.5 --memory 256m \
      --network none --read-only --user 0:0 --entrypoint /bin/sh "$@"
  }
  migrate_tool --mount "type=bind,source=$work/panel/data,target=/old,readonly" \
    --mount "type=volume,source=$legacy_volume,target=/new" "$image" -ec 'cp -a /old/. /new/'
  mv "$work/panel/data" "$work/panel/data-before-migration"
  mkdir -m 0700 "$work/panel/data.migrating"
  migrate_tool --mount "type=volume,source=$legacy_volume,target=/old,readonly" \
    --mount "type=bind,source=$work/panel/data.migrating,target=/new" "$image" \
    -ec 'test -s /old/zfrp.db; test -s /old/secret.key; cp -a /old/. /new/; chmod 0700 /new; chown 10001:10001 /new'
  mv "$work/panel/data.migrating" "$work/panel/data"
  assert_mode "$work/panel/data"
  diff -rq "$work/panel/data-before-migration" "$work/panel/data"
  panel up -d --no-build --pull never zfrp
  ready panel
  login
  echo '保留旧命名卷、复制全部数据并在新目录登录：通过'
fi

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
code=$(field code <<<"$enrollment")
sed -e "s|^      ZFRP_PANEL_URL: .*|      ZFRP_PANEL_URL: \"$ZFRP_PANEL_URL\"|" \
    -e "s|^      ZFRP_ENROLL_CODE: .*|      ZFRP_ENROLL_CODE: \"$code\"|" \
    -e 's|^      # ZFRP_ALLOW_INSECURE: .*|      ZFRP_ALLOW_INSECURE: "true"|' \
    "$src/deploy/docker-compose.agent.yml" > "$agent_file"
if [ -n "$old" ]; then
  # 旧设备镜像不带健康检查，随后升面板时继续复用已接入的旧 agent。
  cat >> "$agent_file" <<'YAML'
    healthcheck:
      test: [CMD, test, -s, /var/lib/zfrp-agent/identity.json]
      interval: 2s
YAML
fi
unset enrollment code
agent up -d --no-build --pull never agent
ready agent
assert_mode "$work/agent/agent-data"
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
echo 'Compose 空目录接入和移除注册码后重建：通过'
[ -n "$old" ] || verify_install

if [ -n "$old" ]; then
  export ZFRP_TEST_IMAGE=$image
  panel up -d --no-deps --no-build --pull never zfrp
  ready panel
  login
  verify_install
  [ "$(node_online)" = "$node" ]
  panel logs --no-color zfrp | grep -E '"migrations_applied":[1-9]'
  backup_ready() {
    api -b cookies "$base/backups" | python3 -c 'import json,sys; sys.exit(not any(b["trigger"] == "pre_migration" and b["status"] == "succeeded" for b in json.load(sys.stdin)["items"]))'
  }
  for _ in $(seq 15); do backup_ready && break; sleep 1; done
  backup_ready
  echo '升级后管理员、节点凭证、迁移前自动备份：通过'
  export ZFRP_TEST_IMAGE=$old
  panel up -d --no-deps --no-build --pull never zfrp
  for _ in $(seq 10); do
    if panel logs --no-color zfrp | grep -q '数据库包含未知迁移'; then
      echo '旧镜像拒绝启动已迁移的数据库：通过'
      exit 0
    fi
    sleep 1
  done
  echo '未看到旧镜像明确拒绝启动' >&2; exit 1
fi
