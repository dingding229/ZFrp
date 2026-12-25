#!/usr/bin/env bash
# 在测试服务器上执行，由 remote.sh 调用：steps.sh <步骤> <根目录> <任务名>
# 只操作名称以 zfrp-<任务名> 开头的容器、镜像、卷，以及共用的 zfrp-gocache 缓存卷。
set -euo pipefail

step=$1 root=$2 task=$3
src=$root/$task/src
prefix=zfrp-$task
builder=$prefix-builder
image=$prefix:test
port=27080

go_image=golang:1.27-alpine
node_image=node:24-alpine
pnpm_version=12.30.1
limits=(--cpus 2 --memory 3g --memory-swap 3g)

lock() { # 服务器上所有任务的构建与重负载测试排队执行
  exec 9>"$root/.build.lock"
  flock -n 9 || { echo "等待其他构建完成……"; flock 9; }
}

in_go() {
  docker run --rm --name "$prefix-go" "${limits[@]}" \
    -v zfrp-gocache:/cache -e GOCACHE=/cache/build -e GOMODCACHE=/cache/mod -e CGO_ENABLED=0 \
    -v "$src:/src" -w /src/backend "$go_image" sh -euc "$1"
}

in_node() { # node_modules 放在卷里，不写入源码目录
  docker run --rm --name "$prefix-node" "${limits[@]}" \
    -v "$prefix-web:/work" -e npm_config_cache=/work/.npm -e npm_config_update_notifier=false -e CI=true \
    -v "$src:/src" -w /work "$node_image" sh -euc "
      pnpm() { npx -y pnpm@$pnpm_version \"\$@\"; }
      gen_types() { npx -y -p typescript@5.9.3 -p openapi-typescript@7.13.0 openapi-typescript /src/api/openapi.yaml -o \"\$1\"; }
      mkdir -p web; find web -mindepth 1 -maxdepth 1 ! -name node_modules -exec rm -rf {} +; cp -r /src/web/. web/
      $1"
}

compose() {
  ZFRP_IMAGE=$image ZFRP_BIND=127.0.0.1:$port docker compose -p "$prefix" -f "$src/deploy/compose.yaml" "$@"
}

fail() { echo "失败：$*" >&2; exit 1; }

expect() { # 路径 状态码 应包含的文字
  local out code
  out=$(curl -sS -m 10 -w '\n%{http_code}' "http://127.0.0.1:$port$1")
  code=${out##*$'\n'}
  [[ $code == "$2" && $out == *"$3"* ]] || fail "GET $1 期望 $2 含“$3”，实际 $code：$out"
  echo "ok  GET $1 -> $code"
}

wait_healthy() {
  local id s
  id=$(compose ps -q panel)
  for _ in $(seq 60); do
    s=$(docker inspect -f '{{.State.Health.Status}}' "$id")
    [ "$s" = healthy ] && { echo "ok  容器健康"; return; }
    sleep 1
  done
  compose logs --tail 50 panel
  fail "容器未变为健康：$s"
}

case $step in
gen)
  lock
  in_go 'go mod tidy'
  in_node 'cd web; pnpm install --lockfile-only --store-dir /work/.store; cp pnpm-lock.yaml /src/web/; gen_types /src/web/src/api/schema.d.ts'
  ;;
fmt)
  in_go 'gofmt -l .' | sed 's|^|backend/|' | tee "$src/../fmt.list"
  in_go 'gofmt -w .'
  ;;
backend)
  lock
  in_go 'test -z "$(gofmt -l .)" || { echo "以下文件未格式化："; gofmt -l .; exit 1; }
    go mod tidy -diff
    go vet ./...
    go build ./...
    go test ./...'
  ;;
web)
  lock
  in_node 'cd web; pnpm install --frozen-lockfile --store-dir /work/.store; npm run type-check; npm run build'
  ;;
api)
  lock
  in_node 'cd /src/api; npx -y @redocly/cli@2.99.0 lint openapi.yaml
    gen_types /tmp/schema.d.ts; cmp /tmp/schema.d.ts /src/web/src/api/schema.d.ts || { echo "接口类型已过期，请运行 gen"; exit 1; }'
  ;;
check)
  for s in api backend web; do bash "$0" "$s" "$root" "$task"; done
  ;;
image)
  lock
  # 独立的 builder：能限制资源，缓存也与服务器上的其他项目隔开。
  docker buildx inspect "$builder" >/dev/null 2>&1 ||
    docker buildx create --name "$builder" --driver docker-container \
      --driver-opt memory=3g --driver-opt memory-swap=3g --driver-opt cpu-period=100000 --driver-opt cpu-quota=200000 >/dev/null
  docker buildx build --builder "$builder" --load -t "$image" -f "$src/deploy/Dockerfile" "$src"
  docker image inspect -f '镜像大小：{{.Size}} 字节' "$image"
  docker run --rm --name "$prefix-version" "$image" version
  ;;
up)
  compose up -d --no-build
  wait_healthy
  ;;
smoke)
  wait_healthy
  expect /healthz 200 ok
  expect /readyz 200 ready
  expect / 200 '<div id="app">'
  expect /tunnels 200 '<div id="app">'
  expect /api/v1/auth/setup 501 not_implemented
  expect /api/v1/nodes 501 not_implemented
  expect /api/v1/none 404 not_found
  asset=$(curl -sS "http://127.0.0.1:$port/" | grep -o '/assets/[^"]*\.js' | head -1)
  [ -n "$asset" ] || fail "首页没有引用脚本"
  expect "$asset" 200 ''
  compose restart panel
  wait_healthy
  runs=$(compose logs --no-log-prefix panel | grep -o '"migrations_applied":[0-9]*' | cut -d: -f2 | xargs)
  echo "各次启动执行的迁移数：$runs"
  # 首次的数量取决于是否从空数据开始（先执行 down 即可），重启后必须为 0。
  [[ $runs =~ ^[0-9]+(\ 0)+$ ]] || fail "重启后不应再次执行迁移"
  ;;
logs) compose logs --tail 200 panel ;;
down) compose down -v ;;
clean)
  lock
  docker ps -aq --filter "name=^$prefix-(panel|go|node|version)" | xargs -r docker rm -f
  docker network ls -q --filter "label=com.docker.compose.project=$prefix" | xargs -r docker network rm
  docker volume ls -q --filter "label=com.docker.compose.project=$prefix" | xargs -r docker volume rm
  docker volume rm -f "$prefix-web" >/dev/null
  if docker buildx inspect "$builder" >/dev/null 2>&1; then docker buildx rm "$builder"; fi
  if docker image inspect "$image" >/dev/null 2>&1; then docker image rm "$image"; fi
  rm -rf "${root:?}/${task:?}"
  echo "已清理 $task。共用缓存卷 zfrp-gocache 保留；确认无人使用后可手动删除。"
  ;;
*) fail "未知步骤 $step" ;;
esac
