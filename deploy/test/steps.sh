#!/usr/bin/env bash
# 在测试服务器上执行，由 remote.sh 通过标准输入传入。
# 参数：<步骤> <根目录> <任务名> <归属标识> <本次调用标识> [面板端口]
#
# 与其他服务共用一台机器，因此所有删除都要先证明目标属于本任务：
#   - 根目录必须带有 .zfrp-test-root 标记，且路径中没有符号链接或 ..；
#   - 任务目录必须带有 .zfrp-task 标记，其中的任务名与归属标识都相同；
#   - Docker 资源只按完整名称查找，创建、复用、删除之前都核对 zfrp.owner 标签；名称与标签都含归属标识。
set -euo pipefail

go_image=golang:1.27-alpine
node_image=node:24-alpine
pnpm_version=12.30.1
check_timeout=1800 # 持有构建锁的 Go / 前端检查容器，单位为秒
port_first=27080 port_last=27179
locks=${ZFRP_SELFTEST_LOCKS:-/run/lock/zfrp-test} # 主机级，所有测试根目录共用；与 remote.sh 一致，仅自检另设

fail() { echo "失败：$*" >&2; exit 1; }

# ---------- 归属检查 ----------

check_args() {
  [[ $task =~ ^[a-z0-9][a-z0-9-]{0,39}$ ]] || fail "任务名无效"
  [[ $owner =~ ^[0-9a-f]{32}$ ]] || fail "归属标识无效"
  [[ $run =~ ^[0-9a-f]{16}$ ]] || fail "调用标识无效"
  [[ -z $want_port || $want_port =~ ^[0-9]{4,5}$ ]] || fail "端口无效"
  [[ $root =~ ^/[A-Za-z0-9._/-]+$ ]] || fail "根目录无效"
  # 规范化后必须与原样相同，由此排除 ..、多余斜杠和任何一级的符号链接。
  [ "$(realpath -m -- "$root")" = "$root" ] || fail "根目录必须是规范路径，不能含符号链接：$root"
  [[ $root =~ ^/[^/]+/[^/]+ ]] || fail "根目录层级过浅：$root"
}

owned_file() { [ -f "$1" ] && [ ! -L "$1" ] && [ -O "$1" ]; }

check_root() {
  owned_file "$root/.zfrp-test-root" || fail "$root 不是 ZFrp 专用测试目录；首次使用请运行 init"
  [ ! -L "$root/.build.lock" ] && [ ! -L "$root/.light.lock" ] || fail "锁文件不能是符号链接"
  mkdir -p -m 700 "$locks"
  [ -d "$locks" ] && [ ! -L "$locks" ] && [ -O "$locks" ] || fail "$locks 不属于当前用户"
}

marker() { printf 'task=%s\nowner=%s\n' "$task" "$owner"; }

check_task() {
  [ -d "$dir" ] && [ ! -L "$dir" ] || fail "没有任务 $task 的目录或它是符号链接：$dir"
  owned_file "$dir/.zfrp-task" || fail "$dir 没有归属标记。若确认是本任务的旧目录，请先运行 claim"
  [ "$(cat "$dir/.zfrp-task")" = "$(marker)" ] || fail "任务名 $task 已被另一个工作区使用，请用 ZFRP_TEST_TASK 指定其他名称"
}

# 每个步骤在执行期间自己持有步骤锁；接管的调用取得它之后才能更换调用标识。
# 因此持锁的连接中断时，已在执行的步骤先完成，之后旧调用的步骤一律被拒绝，两者不会交叉。
# Docker 资源名只由任务名决定，而这把锁是主机级的，所以“核对归属再创建”之间也不会有其他任务插入。
lock_step() { exec 5>>"$locks/$task.step"; flock 5; }

check_run() {
  [ "$(cat "$locks/$task.run" 2>/dev/null)" = "$run" ] || fail "本次调用已失去任务锁"
}

init_root() {
  if [ -e "$root" ]; then
    [ -d "$root" ] || fail "$root 不是目录"
    if owned_file "$root/.zfrp-test-root"; then echo "已初始化"; return; fi
    [ -z "$(ls -A "$root")" ] || fail "$root 不为空，拒绝作为测试目录"
  else
    mkdir -p "$root"
  fi
  echo "ZFrp 测试目录，内容可随时删除" >"$root/.zfrp-test-root"
}

open_task() {
  if [ -e "$dir" ] || [ -L "$dir" ]; then check_task; return; fi
  mkdir "$dir"
  marker >"$dir/.zfrp-task"
}

claim_task() {
  [ -d "$dir" ] && [ ! -L "$dir" ] || fail "没有可认领的目录：$dir"
  if [ -e "$dir/.zfrp-task" ]; then check_task; return; fi
  [ -f "$dir/src/deploy/test/steps.sh" ] || fail "$dir 不像是本脚本创建的目录，拒绝认领"
  marker >"$dir/.zfrp-task"
}

remove_tree() { # 只删除任务目录内的指定子目录
  [ ! -L "$dir/$1" ] || fail "$dir/$1 是符号链接"
  rm -rf --one-file-system -- "${dir:?}/${1:?}"
}

# 上传只写入本次调用的暂存目录；中断的旧上传即使仍在继续，也碰不到已发布的源码。
sync_commit() { # 调用时持有步骤锁，并已核对调用标识
  local old
  mv "$dir/stage.$run" "$src"
  for old in "$dir"/src "$dir"/src.* "$dir"/stage.*; do
    [ "$old" = "$src" ] || [ ! -e "$old" ] || remove_tree "${old##*/}"
  done
}

# ---------- Docker 资源 ----------

labels=() # 在 main 中设置

# 归属标识由工作区标识与规范化的根目录共同得出，用于标签和名称。同一工作区换了根目录就是另一个归属。
ident_of() { printf '%s\n%s\n' "$1" "$2" | sha256sum | cut -c1-32; } # 工作区标识 根目录

inspect_owned() { # 类型 名称；一次查询输出“ID 归属标签”，不存在时返回 1。卷没有 ID，用名称代替
  local format out
  case $1 in
    container | image) format='{{.Id}} {{index .Config.Labels "zfrp.owner"}}' ;;
    network) format='{{.Id}} {{index .Labels "zfrp.owner"}}' ;;
    volume) format='{{.Name}} {{index .Labels "zfrp.owner"}}' ;;
  esac
  if out=$(docker "$1" inspect -f "$format" "$2" 2>&1); then echo "$out"
  elif [[ $out == *[Nn]"o such "* || $out == *"not found"* ]]; then return 1
  else echo "? "; fi # 完全没有标签的镜像，或查询失败：一律按不属于本任务处理
}

require_own() { # 类型 完整名称；不存在，或确属本任务时才继续
  local got
  got=$(inspect_owned "$1" "$2") || return 0
  [ "${got#* }" = "$ident" ] || fail "$1 $2 已存在且不属于本任务，不会使用或覆盖它"
}

# 归属与 ID 取自同一次查询，只删除这个 ID：即使名称随后被别人占用，也不会误删。
# 卷只能按名称删除，靠名称中的归属标识避免与其他任务重名；无法防止外部程序故意使用同一名称。
remove_owned() { # 类型 完整名称
  local got id
  got=$(inspect_owned "$1" "$2") || return 0
  id=${got%% *}
  if [ "${got#* }" != "$ident" ]; then
    echo "跳过 $1 $2：归属标签不符" >&2
    return 0
  fi
  case $1 in
    container) docker container rm -f "$id" >/dev/null ;;
    *) docker "$1" rm "$id" >/dev/null ;;
  esac
  echo "已删除 $1 $2"
}

# ---------- 临时容器 ----------

# 每个临时容器在 $locks 下有一个记录文件，内容是容器 ID，确认容器已不存在后才删除。
# 无法确认时文件留下，成为待清理标记：之后使用同一把资源锁的步骤先核实它，容器仍在运行就拒绝执行。
lane=free # 当前持有的资源锁：build、light 或 free

run_temp() { # 名称后缀 docker run 的其余参数……
  local record=$locks/cid.$lane.$run.$1 name=$prefix-$1
  shift
  # docker 客户端报错不等于容器已停止，由 stop_temp 确认并清理记录。
  docker run --rm --cidfile "$record" --name "$name" "${labels[@]}" "$@" || return
  rm -f -- "$record"
}

container_state() { # ID；输出 running、stopped、gone 或 unknown
  local out
  if out=$(timeout 10 docker container inspect -f '{{.State.Running}}' "$1" 2>&1); then
    if [ "$out" = false ]; then echo stopped; else echo running; fi
  elif [[ $out == *"No such container"* ]]; then echo gone
  else echo unknown; fi
}

# 释放资源锁之前调用：停掉本次调用启动的临时容器，并确认它们已不存在。
# 已知限制：不跟踪 BuildKit 求解器。image 步骤中断时依靠客户端断开来取消构建，构建器可能短暂继续运行；
# 它有自己的 2 核 3 GB 限额。启动构建器在构建锁之外，只拉取镜像和启动进程，不执行构建。
stop_temp() {
  local record id deadline=$((SECONDS + 30))
  for record in "$locks"/cid.*."$run".*; do
    [ -f "$record" ] || continue
    id=$(cat "$record")
    while [ -n "$id" ] && [ "$(container_state "$id")" != gone ]; do
      if [ "$SECONDS" -ge "$deadline" ]; then
        echo "无法确认容器 $id 已停止，已保留待清理标记 $record" >&2
        continue 2
      fi
      timeout 10 docker container rm -f "$id" >/dev/null 2>&1 || sleep 1
    done
    rm -f -- "$record"
  done
}

check_leftover() { # 取得资源锁后调用，此时同类容器都应已结束
  local record id state
  for record in "$locks/cid.$lane".*; do
    [ -f "$record" ] || continue
    id=$(cat "$record")
    state=gone
    [ -z "$id" ] || state=$(container_state "$id")
    case $state in
      running) fail "上次中断留下的容器 $id 仍在运行，请确认归属后手动处理，再重试（标记 $record）" ;;
      unknown) fail "无法核实容器 $id 是否仍在运行（标记 $record）" ;;
      *) rm -f -- "$record" ;;
    esac
  done
}

ensure_volume() {
  require_own volume "$1"
  docker volume create "${labels[@]}" "$1" >/dev/null
}

# 服务器上所有任务的构建与重负载测试排队执行，合计不超过 2 核 3 GB。
# 只在真正构建和测试时持锁；拉取镜像、等待容器就绪、传输文件都在锁外。
# 主机级的锁由所有根目录共用；根目录下的锁用于与旧版脚本互斥，固定先取它。
lock_build() {
  pull_images
  exec 9>>"$root/.build.lock" 8>>"$locks/build.lock"
  wait_lock 9 "等待其他构建完成……"
  wait_lock 8 "等待其他根目录的构建完成……"
  lane=build
  check_leftover
  set_limits 2 3g
}
wait_lock() { # 描述符 提示；排队期间放开步骤锁，允许被接管，轮到后若已被接管就不再继续
  flock -n "$1" || { echo "$2"; flock -u 5; flock "$1"; flock 5; }
  check_run
}
unlock_build() { stop_temp; lane=free; exec 9>&- 8>&-; }

# 校验、格式化等轻量步骤另用一把锁，不与构建互相等待。
lock_light() {
  pull_images
  exec 6>>"$root/.light.lock" 4>>"$locks/light.lock"
  wait_lock 6 "等待其他轻量步骤完成……"
  wait_lock 4 "等待其他根目录的轻量步骤完成……"
  lane=light
  check_leftover
  set_limits 0.5 512m
  npm_cache=npm-light
}
unlock_light() { stop_temp; lane=free; exec 6>&- 4>&-; npm_cache=npm; }

set_limits() { limits=(--cpus "$1" --memory "$2" --memory-swap "$2"); }

pull_images() {
  local i
  for i in "$go_image" "$node_image"; do
    docker image inspect "$i" >/dev/null 2>&1 || docker pull -q "$i"
  done
}

# Go 与 Node 的下载缓存由所有任务共用。npx 的目录不支持并发安装，两把锁各用一个。
npm_cache=npm

# 看门狗运行在检查容器内，不依赖 SSH 会话或 docker 客户端还在。到时让 PID 1 退出，
# 容器内的检查及其子进程一起终止；docker run 将超时状态交还持锁脚本。
run_temp_shell() { # 名称后缀、shell 命令、docker run 的其余参数（含镜像）
  local name=$1 code=$2 rc=0
  shift 2
  if [ "$lane" != build ]; then
    run_temp "$name" "$@" sh -euc "$code"
    return
  fi
  run_temp "$name" "$@" sh -euc '
    trap "exit 124" USR1
    (sleep "$1"; kill -USR1 "$$") &
    sh -euc "$2" &
    rc=0
    wait "$!" || rc=$?
    # 124 只留给看门狗；普通检查的非零状态仍使外层失败。
    if [ "$rc" -eq 124 ]; then exit 1; fi
    exit "$rc"
  ' sh "$check_timeout" "$code" || rc=$?
  if [ "$rc" -eq 124 ]; then
    echo "失败：$name 检查容器运行超时（${check_timeout} 秒）" >&2
  fi
  return "$rc"
}

in_go() {
  run_temp_shell go "$1" "${limits[@]}" \
    -v zfrp-gocache:/cache -e GOCACHE=/cache/build -e GOMODCACHE=/cache/mod -e CGO_ENABLED=0 \
    -v "$src:/src" -w /src/backend "$go_image"
}

in_node() { # node_modules 放在卷里，不写入源码目录
  ensure_volume "$prefix-web"
  run_temp_shell node "
      pnpm() { npx -y pnpm@$pnpm_version \"\$@\"; }
      gen_types() { npx -y -p typescript@5.9.3 -p openapi-typescript@7.13.0 openapi-typescript /src/api/openapi.yaml -o \"\$1\"; }
      mkdir -p web; find web -mindepth 1 -maxdepth 1 ! -name node_modules -exec rm -rf {} +; cp -r /src/web/. web/
      $1" "${limits[@]}" \
    -v "$prefix-web:/work" -v zfrp-nodecache:/cache -e npm_config_cache=/cache/$npm_cache -e npm_config_update_notifier=false -e CI=true \
    -v "$src:/src" -w /work "$node_image"
}

# ---------- 镜像构建器 ----------

# buildx 不能给构建器加标签，因此创建成功后记录它的容器 ID，之后凭 ID 确认仍是原物。
builder_id() { docker container inspect -f '{{.Id}}' "buildx_buildkit_${builder}0" 2>/dev/null; }

own_builder() { # 只认名称完全一致、只有一个节点、容器仍是原物的构建器，buildx rm 会删除全部节点
  local id
  [ -s "$dir/builder" ] && id=$(builder_id) && [ "$id" = "$(cat "$dir/builder")" ] &&
    [ "$(docker buildx inspect "$builder" 2>/dev/null | awk '$1 == "Name:" { print $2 }')" = "$builder"$'\n'"${builder}0" ]
}

ensure_builder() {
  if own_builder; then return; fi
  if docker buildx inspect "$builder" >/dev/null 2>&1 || builder_id >/dev/null ||
    docker volume inspect "buildx_buildkit_${builder}0_state" >/dev/null 2>&1; then
    fail "构建器 $builder 已存在，但无法证明属于本任务，请确认后手动处理"
  fi
  rm -f -- "$dir/builder"
  # 独立的构建器：能限制资源，缓存也与服务器上的其他项目隔开。名称已存在时 create 会失败。
  docker buildx create --name "$builder" --driver docker-container \
    --driver-opt memory=3g --driver-opt memory-swap=3g --driver-opt cpu-period=100000 --driver-opt cpu-quota=200000 >/dev/null
  if ! docker buildx inspect --bootstrap "$builder" >/dev/null || ! builder_id >"$dir/builder"; then
    docker buildx rm "$builder" || true # 刚由本次调用创建
    fail "构建器启动失败"
  fi
}

remove_builder() {
  if own_builder; then
    docker buildx rm "$builder"
  elif docker buildx inspect "$builder" >/dev/null 2>&1 || builder_id >/dev/null; then
    echo "跳过构建器 $builder：无法证明属于本任务，请确认后手动处理" >&2
  fi
}

# ---------- 面板 ----------

compose() {
  ZFRP_TEST_IMAGE=$image ZFRP_TEST_PORT=$(cat "$dir/port") ZFRP_TEST_OWNER=$ident ZFRP_TEST_PANEL_NAME=$prefix-panel-1 \
    docker compose -p "$prefix" -f "$dir/panel/docker-compose.yml" -f "$dir/panel/compose.test.yaml" -f "$dir/panel/image.test.yaml" "$@"
}

assign_port() { # 保留已分配的；否则选一个没有被监听、也没有分给其他任务的
  if [ -s "$dir/port" ] && [ -z "$want_port" ]; then return; fi
  exec 7>>"$locks/ports.lock"
  flock 7
  local p used
  used=" $(cat "$root"/*/port 2>/dev/null | tr '\n' ' ') $(ss -Hltn | awk '{sub(/.*:/, "", $4); print $4}' | tr '\n' ' ') "
  for p in ${want_port:-$(seq $port_first $port_last)}; do
    if [[ $used != *" $p "* ]]; then echo "$p" >"$dir/port"; break; fi
  done
  flock -u 7
  [ -s "$dir/port" ] && { [ -z "$want_port" ] || [ "$(cat "$dir/port")" = "$want_port" ]; } || fail "没有可用的端口"
}

panel_id() {
  local id got
  id=$(compose ps -aq zfrp)
  [ -n "$id" ] || fail "面板没有启动，请先执行 up"
  got=$(inspect_owned container "$id") && [ "${got#* }" = "$ident" ] || fail "面板容器不属于本任务"
  echo "$id"
}

wait_healthy() {
  local id s
  id=$(panel_id)
  for _ in $(seq 60); do
    s=$(docker inspect -f '{{.State.Health.Status}}' "$id")
    [ "$s" = healthy ] && { echo "ok  容器健康"; return; }
    sleep 1
  done
  docker logs --tail 50 "$id"
  fail "容器未变为健康：$s"
}

expect() { # 路径 状态码 应包含的文字
  local out code
  out=$(curl -sS -m 10 -w '\n%{http_code}' "http://$addr$1")
  code=${out##*$'\n'}
  [[ $code == "$2" && $out == *"$3"* ]] || fail "GET $1 期望 $2 含“$3”，实际 $code：$out"
  echo "ok  GET $1 -> $code"
}

smoke() {
  local id addr asset runs
  wait_healthy
  id=$(panel_id)
  addr=$(docker port "$id" 8080/tcp) # 取自本任务的容器，不会测到别人的面板
  [[ $addr == 127.0.0.1:* ]] || fail "测试面板没有只绑定本机：$addr"
  expect /healthz 200 ok
  expect /readyz 200 ready
  expect / 200 '<div id="app">'
  expect /tunnels 200 '<div id="app">'
  expect /api/v1/auth/setup 200 initialized
  expect /api/v1/nodes 401 unauthorized
  expect /api/v1/none 404 not_found
  asset=$(curl -sS "http://$addr/" | grep -o '/assets/[^"]*\.js' | head -1)
  [ -n "$asset" ] || fail "首页没有引用脚本"
  expect "$asset" 200 ''
  docker restart "$id" >/dev/null
  wait_healthy
  runs=$(docker logs "$id" 2>&1 | grep -o '"migrations_applied":[0-9]*' | cut -d: -f2 | xargs)
  echo "各次启动执行的迁移数：$runs"
  # 首次的数量取决于是否从空数据开始，重启后必须为 0。
  [[ $runs =~ ^[0-9]+(\ 0)+$ ]] || fail "重启后不应再次执行迁移"
}

down() {
  remove_owned container "$prefix-agent-1"
  remove_owned container "$prefix-panel-1"
  remove_owned container "$prefix-agent-init-1"
  remove_owned container "$prefix-panel-init-1"
  remove_owned container "$prefix-guard"
  remove_owned container "$prefix-migrate-tool"
  remove_owned container "$prefix-ip-browser"
  remove_owned network "$prefix-ip-net"
  remove_owned network "${prefix}_default"
  remove_owned volume "${prefix}_agent"
  remove_owned volume "${prefix}_data"
  remove_owned volume "$prefix-migration"
  for suffix in frps frpc legacy target blocked-server blocked-agent; do remove_owned container "$prefix-$suffix"; done
  remove_owned network "$prefix-image-net"
  remove_owned volume "$prefix-legacy-data"
  remove_owned volume "$prefix-legacy-agent"
}

clean() {
  local name
  down
  if [ "$task" = o6 ]; then
    remove_owned container "$prefix-load"
    remove_owned container "$prefix-image-audit"
  fi
  for name in go node version; do remove_owned container "$prefix-$name"; done
  remove_owned volume "$prefix-web"
  remove_owned image "$image"
  remove_owned image "$prefix:old"
  if [ "$task" = o6 ]; then
    # Rebuilding :test can leave the previous image untagged. Remove only the
    # image IDs carrying both this task and this worktree's ownership label.
    local previous
    previous=$(timeout 20 docker image ls --quiet --no-trunc --filter dangling=true \
      --filter "label=zfrp.task=$task" --filter "label=zfrp.owner=$ident")
    for name in $previous; do remove_owned image "$name"; done
  fi
  remove_builder
  check_task # 删除前再确认一次
  rm -rf --one-file-system -- "${dir:?}"
  rm -f -- "$locks/$task.run"
  echo "已清理 $task。共用缓存卷 zfrp-gocache、zfrp-nodecache 保留；确认无人使用后可手动删除。"
}

# ---------- 检查 ----------

check_api() {
  in_node 'cd /src/api; npx -y @redocly/cli@2.99.0 lint openapi.yaml
    gen_types /tmp/schema.d.ts; cmp /tmp/schema.d.ts /src/web/src/api/schema.d.ts || { echo "接口类型已过期，请运行 gen"; exit 1; }'
}

check_backend() {
  in_go 'apk add --no-cache curl wget
    test -z "$(gofmt -l .)" || { echo "以下文件未格式化："; gofmt -l .; exit 1; }
    go mod tidy -diff
    go vet ./...
    go build ./...
    # TestE2E 前缀为真实二进制联调，模块可在自己的目录添加。临时路径每次不同，
    # 读取该变量的包不复用联调结果缓存，未读取的普通测试仍可复用缓存。
    e2e_dir=$(mktemp -d)
    trap "rm -rf -- \"$e2e_dir\"" EXIT
    # Only the dedicated E2E executable samples faster; release builds keep 30s.
    go build -ldflags "-X github.com/dingding229/ZFrp/backend/internal/agent/collector.e2eSampleInterval=5s" -o "$e2e_dir/zfrp" ./cmd/zfrp
    export ZFRP_E2E_BINARY="$e2e_dir/zfrp"
    rc=0
    go test -v ./... >"$e2e_dir/tests.log" 2>&1 || rc=$?
    cat "$e2e_dir/tests.log"
    count=$(grep -cE "^--- (PASS|FAIL): TestE2E" "$e2e_dir/tests.log" || true)
    echo "实际运行的 Go 二进制联调用例：$count"
    skipped=$(sed -nE "s/^[[:blank:]]*--- SKIP: (TestE2E[^[:space:]]*).*/\1/p" "$e2e_dir/tests.log")
    if [ -n "$skipped" ]; then
      printf "%s\n%s\n" "失败：以下 Go 二进制联调用例被跳过：" "$skipped"
      exit 1
    fi
    for test in TestInstallScript TestInstallCommandRefusesDowngrade TestInstallScriptRejectsDownload; do
      grep -qE "^--- PASS: $test \\(" "$e2e_dir/tests.log" || { echo "失败：$test 未通过或没有运行" >&2; exit 1; }
    done
    test "$rc" -eq 0 && test "$count" -gt 0'
}

check_web() {
  in_node 'cd web; pnpm install --frozen-lockfile --store-dir /cache/pnpm
    count=$(find src -type f -name "*.test.mjs" | wc -l)
    echo "前端测试文件：$count"
    find src -type f -name "*.test.mjs" -exec node --test --test-timeout=60000 {} +
    npm run type-check; npm run build'
}

check_all() { # 接口校验先行；后端与前端在同一次持锁内并行，各用一半资源
  local backend web rc=0
  lock_light
  check_api
  unlock_light
  lock_build
  set_limits 1 1536m
  check_backend >"$dir/backend.log" 2>&1 &
  backend=$!
  check_web >"$dir/web.log" 2>&1 &
  web=$!
  wait "$backend" || { echo "失败：backend" >&2; rc=1; }
  wait "$web" || { echo "失败：web" >&2; rc=1; }
  rm -f -- "$dir/o6-check.log"
  if [ "$rc" = 0 ]; then
    set_limits 2 3g
    in_go 'sh /src/tests/load/build.sh check' >"$dir/o6-check.log" 2>&1 || rc=1
  fi
  unlock_build
  echo "-- backend"; cat "$dir/backend.log"
  echo "-- web"; cat "$dir/web.log"
  if [ -f "$dir/o6-check.log" ]; then echo '-- O6 simulator'; cat "$dir/o6-check.log"; fi
  return "$rc"
}

# ---------- 自检 ----------

# 在独立的临时根目录中建立名称相近的几个任务，清理其中一个，确认其余不受影响。
selftest() {
  local self=$src/deploy/test/steps.sh base=$dir/selftest a b o1 o2 r t kind bad=0 l own1 own2 p na nf
  [ -f "$self" ] || fail "缺少源码"
  o1=$(printf 1%.0s {1..32}) o2=$(printf 2%.0s {1..32}) r=$(printf a%.0s {1..16})
  a=st$(od -An -N3 -tx1 /dev/urandom | tr -d ' \n')
  remove_tree selftest
  mkdir "$base"
  l=$base/locks # 不碰主机上真实的锁与标记
  own1=$(ident_of "$o1" "$base/root") own2=$(ident_of "$o2" "$base/root")
  na=zfrp-$a-${own1:0:12} nf=zfrp-${a}f-${own1:0:12}
  call() { ZFRP_SELFTEST_LOCKS=$l bash "$self" "$@" </dev/null; }
  refuse() { # 说明 期望的原因 参数……；原因也要相符，避免因其他错误而碰巧通过
    local why=$1 want=$2 out
    shift 2
    if out=$(call "$@" 2>&1); then echo "错误：应拒绝 $why"; bad=1
    elif [[ $out != *"$want"* ]]; then echo "错误：拒绝 $why 的原因不符：$out"; bad=1
    else echo "ok  拒绝 $why"; fi
  }
  keep() { if "${@:2}" >/dev/null 2>&1; then echo "ok  保留 $1"; else echo "错误：$1 被误删"; bad=1; fi; }
  gone() { if "${@:2}" >/dev/null 2>&1; then echo "错误：$1 未删除"; bad=1; else echo "ok  已删除 $1"; fi; }

  mkdir -p "$base/other/$a/src" && ln -s "$base/other" "$base/link"
  refuse "没有标记的根目录" 不是 open "$base/other" "$a" "$o1" "$r"
  refuse "初始化非空目录" 不为空 init "$base/other" "$a" "$o1" "$r"
  call init "$base/root" "$a" "$o1" "$r"
  refuse "含 .. 的根目录" 规范路径 open "$base/other/../root" "$a" "$o1" "$r"
  ln -s "$base/root" "$base/rootlink"
  refuse "符号链接根目录" 规范路径 open "$base/rootlink" "$a" "$o1" "$r"
  refuse "含 .. 的任务名" 任务名无效 clean "$base/root" ../other "$o1" "$r"
  ln -s "$base/other" "$base/root/$a-link"
  refuse "符号链接任务目录" 符号链接 clean "$base/root" "$a-link" "$o1" "$r"

  # a 是要清理的任务；其余名称以它开头，其中 $a-panel 等正是旧的前缀匹配会误伤的。
  for t in "$a" "$a-panel" "$a-go" "$a-web" "${a}x"; do
    b=$o2; [ "$t" != "$a" ] || b=$o1
    call open "$base/root" "$t" "$b" "$r"
    b=$(ident_of "$b" "$base/root")
    p=zfrp-$t-${b:0:12}
    docker volume create --label zfrp.owner="$b" "$p-web" >/dev/null
    docker volume create --label zfrp.owner="$b" "${p}_data" >/dev/null
    docker network create --label zfrp.owner="$b" "${p}_default" >/dev/null
    for kind in panel-1 go; do
      docker create --name "$p-$kind" --label zfrp.owner="$b" --network none "$node_image" true >/dev/null
    done
  done
  printf %s "$r" >"$l/$a.run"
  # 名称与本任务完全相同、但归属不同的资源也不能删除。
  docker create --name "$na-node" --label zfrp.owner="$own2" --network none "$node_image" true >/dev/null

  refuse "归属不同的清理" 另一个工作区 clean "$base/root" "$a" "$o2" "$r"
  refuse "未持有任务锁的清理" 失去任务锁 clean "$base/root" "$a" "$o1" "$(printf b%.0s {1..16})"
  call clean "$base/root" "$a" "$o1" "$r" >/dev/null

  gone "本任务目录" test -e "$base/root/$a"
  gone "本任务容器" docker container inspect "$na-go"
  gone "本任务卷" docker volume inspect "$na-web"
  gone "本任务网络" docker network inspect "${na}_default"
  keep "同名但归属不同的容器" docker container inspect "$na-node"
  keep "根目录外的同名目录" test -d "$base/other/$a/src"
  for t in "$a-panel" "$a-go" "$a-web" "${a}x"; do
    p=zfrp-$t-${own2:0:12}
    keep "$t 的目录" test -f "$base/root/$t/.zfrp-task"
    keep "$t 的卷与网络" docker volume inspect "$p-web" "${p}_data"
    keep "$t 的网络" docker network inspect "${p}_default"
    keep "$t 的容器" docker container inspect "$p-panel-1" "$p-go"
  done

  # 名称完全相同、但属于别人的资源：up、image 不能使用或替换，clean 不能删除。
  local f=${a}f r2 before after
  r2=$(printf c%.0s {1..16})
  call open "$base/root" "$f" "$o1" "$r"
  printf %s "$r" >"$l/$f.run"
  foreign() {
    docker inspect -f '{{.Id}} {{.Created}}' "$nf-panel-1" "buildx_buildkit_$nf-builder0"
    docker image inspect -f '{{.Id}}' "$nf:test"
    docker volume inspect -f '{{.CreatedAt}} {{.Labels}}' "${nf}_data"
    docker network inspect -f '{{.Id}}' "${nf}_default"
  }
  docker network create "${nf}_default" >/dev/null
  refuse "启动时使用同名异主的网络" "network ${nf}_default 已存在" up "$base/root" "$f" "$o1" "$r"
  docker volume create --label zfrp.owner="$own2" "${nf}_data" >/dev/null
  docker create --name "$nf-panel-1" --label zfrp.owner="$own2" --network none "$node_image" true >/dev/null
  refuse "启动时重建同名异主的容器" "container $nf-panel-1 已存在" up "$base/root" "$f" "$o1" "$r"
  docker create --name "buildx_buildkit_$nf-builder0" --network none "$node_image" true >/dev/null
  refuse "使用同名异主的构建器" "无法证明属于本任务" image "$base/root" "$f" "$o1" "$r"
  touch "$base/root/$f/builder" # 旧脚本在创建之前就留下的标记，不能证明归属
  refuse "只凭空标记使用构建器" "无法证明属于本任务" image "$base/root" "$f" "$o1" "$r"
  docker tag "$node_image" "$nf:test"
  refuse "覆盖同名异主的镜像" "image $nf:test 已存在" image "$base/root" "$f" "$o1" "$r"

  # 被接管的旧调用不能发布源码，也碰不到新调用的快照。
  call sync-begin "$base/root" "$f" "$o1" "$r"
  printf %s "$r2" >"$l/$f.run"
  call sync-begin "$base/root" "$f" "$o1" "$r2"
  echo new >"$base/root/$f/stage.$r2/x"
  echo old >"$base/root/$f/stage.$r/x"
  refuse "被接管的调用发布源码" 失去任务锁 sync-commit "$base/root" "$f" "$o1" "$r"
  call sync-commit "$base/root" "$f" "$o1" "$r2"
  keep "新调用的快照" grep -qx new "$base/root/$f/src.$r2/x"
  gone "旧调用的暂存目录" test -e "$base/root/$f/stage.$r"

  before=$(foreign)
  call clean "$base/root" "$f" "$o1" "$r2" >/dev/null 2>&1
  after=$(foreign) || true
  gone "同名异主任务的目录" test -e "$base/root/$f"
  keep "同名异主的容器、构建器、镜像、卷与网络" test "$before" = "$after"

  # 同一工作区、同一任务名，换了根目录：不能清理另一个根的资源，也不能自行建立任务。
  local m=${a}m nm id
  nm=zfrp-$m-${own1:0:12}
  call open "$base/root" "$m" "$o1" "$r"
  docker volume create --label zfrp.owner="$own1" "${nm}_data" >/dev/null
  docker network create --label zfrp.owner="$own1" "${nm}_default" >/dev/null
  docker create --name "$nm-panel-1" --label zfrp.owner="$own1" --network none "$node_image" true >/dev/null
  docker create --name "buildx_buildkit_$nm-builder0" --network none "$node_image" true >/dev/null
  call init "$base/root2" "$m" "$o1" "$r"
  printf %s "$r" >"$l/$m.run"
  refuse "在没有任务标记的根目录清理" "没有任务 $m" verify "$base/root2" "$m" "$o1" "$r"
  refuse "在没有任务标记的根目录直接 clean" "没有任务 $m" clean "$base/root2" "$m" "$o1" "$r"
  gone "清理时自行建立的任务" test -e "$base/root2/$m"
  call open "$base/root2" "$m" "$o1" "$r"
  call down "$base/root2" "$m" "$o1" "$r" >/dev/null
  call clean "$base/root2" "$m" "$o1" "$r" >/dev/null
  keep "另一个根的容器与构建器" docker container inspect "$nm-panel-1" "buildx_buildkit_$nm-builder0"
  keep "另一个根的卷" docker volume inspect "${nm}_data"
  keep "另一个根的网络" docker network inspect "${nm}_default"

  # 查询归属之后、删除之前，同名容器被换成别人的。
  docker create --name "$nm-go" --label zfrp.owner="$own1" --network none "$node_image" true >/dev/null
  (
    ident=$own1
    docker() {
      local rc=0
      command docker "$@" || rc=$?
      if [ "$2" = inspect ] && [ ! -e "$base/swapped" ]; then
        touch "$base/swapped"
        command docker rename "$nm-go" "$nm-old"
        command docker create --name "$nm-go" --label zfrp.owner="$own2" --network none "$node_image" true >/dev/null
      fi
      return "$rc"
    }
    remove_owned container "$nm-go" >/dev/null
  )
  gone "查询时的原容器" docker container inspect "$nm-old"
  keep "查询后顶替同名的容器" docker container inspect "$nm-go"

  # 待清理标记对应的容器仍在运行时，不能开始构建，也不自动删除它。
  id=$(docker run -d --name "$nm-leak" --network none --cpus 0.1 --memory 64m "$node_image" sleep 600)
  printf %s "$id" >"$l/cid.build.$r2.go"
  printf %s "$r" >"$l/$m.run"
  refuse "有未停止的遗留容器时构建" "$id 仍在运行" backend "$base/root" "$m" "$o1" "$r"
  keep "遗留容器与待清理标记" test "$(docker inspect -f '{{.State.Running}}' "$id") $(cat "$l/cid.build.$r2.go")" = "true $id"

  # 收尾：名称含随机串，都是上面刚创建的。
  docker container rm -f "$id" >/dev/null
  docker container rm "$nm-go" "$nm-panel-1" "buildx_buildkit_$nm-builder0" >/dev/null
  docker volume rm "${nm}_data" >/dev/null
  docker network rm "${nm}_default" >/dev/null
  docker container rm "$na-node" "$nf-panel-1" "buildx_buildkit_$nf-builder0" >/dev/null
  docker image rm "$nf:test" >/dev/null # 只去掉标签，镜像本身仍有原标签
  docker volume rm "${nf}_data" >/dev/null
  docker network rm "${nf}_default" >/dev/null
  for t in "$a-panel" "$a-go" "$a-web" "${a}x"; do
    printf %s "$r" >"$l/$t.run"
    call clean "$base/root" "$t" "$o2" "$r" >/dev/null
  done
  [ -z "$(docker ps -aq --filter "name=zfrp-$a"; docker volume ls -q --filter "name=zfrp-$a"; docker network ls -q --filter "name=zfrp-$a")" ] ||
    { echo "错误：自检残留了 Docker 资源"; bad=1; }
  remove_tree selftest
  [ "$bad" = 0 ] || fail "自检未通过"
  echo "自检通过"
}

# ---------- 入口 ----------

o6_status_readonly() {
  [ "$task" = o6 ] || fail 'O6 steps require ZFRP_TEST_TASK=o6'
  check_task
  [ ! -L "$dir/o6-run" ] || fail 'unexpected O6 data directory symlink'
  local found cid file path
  found=$(inspect_owned container "$prefix-load") || { echo 'No O6 load container'; return; }
  [ "${found#* }" = "$ident" ] || fail 'O6 container ownership mismatch'
  cid=${found%% *}
  timeout 10 docker inspect -f 'status={{.State.Status}} exit={{.State.ExitCode}} oom={{.State.OOMKilled}} user={{.Config.User}} nano_cpus={{.HostConfig.NanoCpus}} memory_bytes={{.HostConfig.Memory}}' "$cid"
  timeout 10 docker logs --tail 12 "$cid" 2>&1
  for file in samples.jsonl fixture.json scale.json soak.json failure.json; do
    path="$dir/o6-run/$file"
    [ ! -L "$path" ] || fail 'unexpected report symlink'
    if [ -f "$path" ]; then
      if [ "$file" = samples.jsonl ]; then tail -n 1 "$path"; else cat "$path"; fi
    fi
  done
}

o6_wait_readonly() {
  [ "$task" = o6 ] || fail 'O6 steps require ZFRP_TEST_TASK=o6'
  check_task
  local found status
  found=$(inspect_owned container "$prefix-load") || fail 'no O6 load container'
  [ "${found#* }" = "$ident" ] || fail 'O6 container ownership mismatch'
  status=$(timeout 25h docker wait "${found%% *}") || fail 'O6 wait failed or timed out'
  o6_status_readonly
  [ "$status" = 0 ] || fail "O6 exited with status $status"
}

main() {
  step=$1 root=$2 task=$3 owner=$4 run=$5 want_port=${6:-}
  check_args
  ident=$(ident_of "$owner" "$root")
  dir=$root/$task prefix=zfrp-$task-${ident:0:12}
  src=$dir/src.$run # 每次调用使用自己的源码快照
  builder=$prefix-builder image=$prefix:test
  labels=(--label "zfrp.task=$task" --label "zfrp.owner=$ident")

  if [ "$step" = init ]; then init_root; return; fi
  check_root
  case $step in
    open) open_task; return ;;
    claim) claim_task; return ;;
    verify) check_task; return ;; # 清理类步骤使用：只核对，不建立任务
    o6-status) o6_status_readonly; return ;;
    o6-wait) o6_wait_readonly; return ;;
  esac
  # 连接中断会让写输出失败。忽略 SIGPIPE，使脚本走正常的退出流程，在仍持有各把锁时停掉未结束的临时容器。
  trap '' PIPE
  lock_step
  check_task
  check_run
  trap 'stop_temp || true' EXIT

  case $step in
    o6-build | o6-profile | o6-scale | o6-quick | o6-short | o6-soak)
      . "$src/tests/load/runner.sh" ;;
  esac
  case $step in
    o6-fmt)
      [ "$task" = o6 ] || fail 'O6 steps require ZFRP_TEST_TASK=o6'
      lock_light
      in_go 'gofmt -w /src/tests/load/*.go' ;;
    o6-build) o6_build ;;
    o6-profile) o6_profile ;;
    o6-scale) o6_start scale 30m; o6_wait_scale ;;
    o6-quick) o6_start soak 3m ;;
    o6-short) o6_start soak 30m ;;
    o6-soak) o6_start soak 24h ;;
    o6-report | o6-stop)
      [ "$task" = o6 ] || fail 'O6 steps require ZFRP_TEST_TASK=o6'
      case $step in
        o6-report)
          [ ! -L "$dir/o6-run" ] && cd "$dir/o6-run"
          reports=()
          for file in samples.jsonl fixture.json scale.json soak.json failure.json; do
            if [ -f "$file" ] && [ ! -L "$file" ]; then reports+=("$file"); fi
          done
          [ "${#reports[@]}" -gt 0 ] || fail 'no O6 reports yet'
          tar -czf - "${reports[@]}" ;;
        o6-stop) remove_owned container "$prefix-load"; remove_tree o6-run ;;
      esac ;;

    sync-begin) mkdir "$dir/stage.$run" ;;
    sync-commit) sync_commit ;;
    gen)
      lock_light
      in_go 'go mod tidy'
      in_node 'cd web; pnpm install --lockfile-only --store-dir /cache/pnpm; cp pnpm-lock.yaml /src/web/; gen_types /src/web/src/api/schema.d.ts'
      ;;
    fmt)
      lock_light
      in_go 'gofmt -l .' | sed 's|^|backend/|' | tee "$src/.fmt.list"
      in_go 'gofmt -w .'
      ;;
    backend) lock_build; check_backend ;;
    web) lock_build; check_web ;;
    api) lock_light; check_api ;;
    check) check_all ;;
    image)
      require_own image "$image"
      ensure_builder
      lock_build
      timeout "$check_timeout" docker buildx build --builder "$builder" --load "${labels[@]}" -t "$image" -f "$src/deploy/Dockerfile" "$src"
      unlock_build
      docker image inspect -f '镜像大小：{{.Size}} 字节' "$image"
      run_temp version --cpus 0.5 --memory 128m "$image" version
      ;;
    image-platforms)
      ensure_builder
      lock_build
      timeout "$check_timeout" docker buildx build --builder "$builder" --platform linux/amd64,linux/arm64 \
        --provenance=false --output "type=oci,dest=$src/platforms.tar" -f "$src/deploy/Dockerfile" "$src"
      timeout 120 python3 "$src/deploy/test/verify-image.py" "$src/platforms.tar"
      rm -f -- "$src/platforms.tar"
      unlock_build
      ;;
    image-init-smoke)
      require_own image "$image"
      for name in panel-1 panel-init-1 frps frpc legacy target blocked-server blocked-agent; do
        ! docker container inspect "$prefix-$name" >/dev/null 2>&1 || fail "测试容器已存在：$name"
      done
      ! docker network inspect "$prefix-image-net" >/dev/null 2>&1 || fail '测试网络已存在'
      for name in legacy-data legacy-agent; do
        ! docker volume inspect "$prefix-$name" >/dev/null 2>&1 || fail "测试数据卷已存在：$name"
      done
      assign_port
      timeout 120 docker pull dingding229/zfrp:1.0.0
      timeout 120 docker pull dingding229/zfrp:1.0.1
      lock_build
      work=$(mktemp -d "$dir/image-init-smoke.XXXXXX")
      timeout 720 python3 "$src/deploy/test/image-init-smoke.py" "$src" "$prefix" "$ident" "$(cat "$dir/port")" "$image" "$work"
      unlock_build
      ;;
    ip-smoke | ip-smoke-hub)
      for name in "$prefix-panel-1" "$prefix-panel-init-1" "$prefix-agent-1" "$prefix-ip-browser"; do
        ! docker container inspect "$name" >/dev/null 2>&1 || fail "测试容器已存在：$name"
      done
      ! docker network inspect "$prefix-ip-net" >/dev/null 2>&1 || fail '测试网络已存在'
      assign_port
      if [ "$step" = ip-smoke-hub ]; then
        image=dingding229/zfrp:latest
        timeout 120 docker pull "$image"
      else
        require_own image "$image"
      fi
      timeout 180 docker pull mcr.microsoft.com/playwright:v1.53.2-noble
      lock_build
      work=$(mktemp -d "$dir/ip-smoke.XXXXXX")
      timeout 300 bash "$src/deploy/test/ip-smoke.sh" "$src" "$prefix" "$ident" "$(cat "$dir/port")" "$work" "$image"
      unlock_build
      ;;
    install-smoke | install-smoke-hub)
      if [ "$step" = install-smoke-hub ]; then
        # 只拉取公共发行镜像，不重打标签、不删除共享镜像。
        image=dingding229/zfrp:latest
        timeout 120 docker pull "$image"
      else
        require_own image "$image"
      fi
      old="$prefix:old"
      if [ -f "$src/deploy/test/o5-baseline.tar" ]; then
        require_own image "$old"
        ensure_builder
        lock_build
        mkdir "$src/old"
        tar --no-same-owner -xf "$src/deploy/test/o5-baseline.tar" -C "$src/old"
        rm -f -- "$src/deploy/test/o5-baseline.tar"
        timeout "$check_timeout" docker buildx build --builder "$builder" --load "${labels[@]}" \
          -t "$old" -f "$src/deploy/Dockerfile" "$src/old"
        unlock_build
      else
        old=
      fi
      require_own container "$prefix-panel-1"
      require_own network "${prefix}_default"
      require_own volume "${prefix}_data"
      require_own container "$prefix-agent-1"
      require_own container "$prefix-panel-init-1"
      require_own container "$prefix-agent-init-1"
      require_own volume "${prefix}_agent"
      require_own volume "$prefix-migration"
      assign_port
      # 复用当前任务的资源名，但不能覆盖已有的测试数据。
      for name in "$prefix-panel-1" "$prefix-agent-1" "$prefix-panel-init-1" "$prefix-agent-init-1" "$prefix-guard" "$prefix-migrate-tool"; do
        ! docker container inspect "$name" >/dev/null 2>&1 || fail "请先清理本任务已有的容器：$name"
      done
      for name in "${prefix}_data" "${prefix}_agent" "$prefix-migration"; do
        ! docker volume inspect "$name" >/dev/null 2>&1 || fail "请先清理本任务已有的数据卷：$name"
      done
      work=$(mktemp -d "$dir/install-smoke.XXXXXX")
      timeout 360 bash "$src/deploy/test/install-smoke.sh" "$src" "$prefix" "$ident" \
        "$(cat "$dir/port")" "$image" "$old" "$work" "$step"
      ;;
    up)
      require_own container "$prefix-panel-1"
      require_own network "${prefix}_default"
      require_own volume "${prefix}_data"
      require_own image "$image"
      assign_port
      # 配置和绑定目录独立于源码快照；down 保留数据，只有 clean 删除。
      [ ! -L "$dir/panel" ] || fail "面板目录不应是符号链接"
      mkdir -p "$dir/panel"
      cp "$src/deploy/docker-compose.yml" "$src/deploy/test/compose.test.yaml" "$dir/panel/"
      cat > "$dir/panel/image.test.yaml" <<'YAML'
services:
  zfrp:
    image: ${ZFRP_TEST_IMAGE:?}
YAML
      require_own container "$prefix-panel-init-1"
      compose up -d --no-build
      wait_healthy
      echo "面板地址（仅服务器本机）：$(docker port "$(panel_id)" 8080/tcp)"
      ;;
    smoke) smoke ;;
    logs) docker logs --tail 200 "$(panel_id)" ;;
    down) down ;;
    clean) clean ;;
    selftest) selftest ;;
    *) fail "未知步骤 $step" ;;
  esac
}

# 脚本从标准输入读取，先整体解析，再切断标准输入，防止子进程读走剩余内容。
main "$@" </dev/null
exit
