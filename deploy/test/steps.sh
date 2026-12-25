#!/usr/bin/env bash
# 在测试服务器上执行，由 remote.sh 通过标准输入传入。
# 参数：<步骤> <根目录> <任务名> <归属标识> <本次调用标识> [面板端口]
#
# 与其他服务共用一台机器，因此所有删除都要先证明目标属于本任务：
#   - 根目录必须带有 .zfrp-test-root 标记，且路径中没有符号链接或 ..；
#   - 任务目录必须带有 .zfrp-task 标记，其中的任务名与归属标识都相同；
#   - Docker 资源只按完整名称查找，创建、复用、删除之前都核对 zfrp.owner 标签。
set -euo pipefail

go_image=golang:1.27-alpine
node_image=node:24-alpine
pnpm_version=12.30.1
port_first=27080 port_last=27179
locks=/run/lock/zfrp-test # 主机级，所有测试根目录共用；与 remote.sh 一致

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
  [ -d "$dir" ] && [ ! -L "$dir" ] || fail "任务目录不存在或是符号链接：$dir"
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

label_of() { # 类型 名称；不存在时返回 1，没有标签时输出为空
  docker "$1" inspect "$2" >/dev/null 2>&1 || return 1
  case $1 in
    image | container) docker "$1" inspect -f '{{index .Config.Labels "zfrp.owner"}}' "$2" ;;
    *) docker "$1" inspect -f '{{index .Labels "zfrp.owner"}}' "$2" ;;
  esac
}

stop_temp() { # 持有步骤锁时，这些名称的容器只可能是本步骤或已中断的步骤留下的
  local name
  for name in go node version; do remove_owned container "$prefix-$name"; done
}

require_own() { # 类型 完整名称；不存在，或确属本任务时才继续
  local got
  got=$(label_of "$1" "$2") || return 0
  [ "$got" = "$owner" ] || fail "$1 $2 已存在且不属于本任务，不会使用或覆盖它"
}

remove_owned() { # 类型 完整名称
  local got id=$2
  got=$(label_of "$1" "$2") || return 0
  if [ "$got" != "$owner" ]; then
    echo "跳过 $1 $2：归属标签不符" >&2
    return 0
  fi
  case $1 in
    container)
      id=$(docker container inspect -f '{{.Id}}' "$2")
      docker container rm -f "$id" >/dev/null
      ;;
    network)
      id=$(docker network inspect -f '{{.Id}}' "$2")
      docker network rm "$id" >/dev/null
      ;;
    *) docker "$1" rm "$2" >/dev/null ;;
  esac
  echo "已删除 $1 $2"
}

ensure_volume() {
  docker volume create "${labels[@]}" "$1" >/dev/null
  [ "$(label_of volume "$1")" = "$owner" ] || fail "卷 $1 已存在且没有本任务的归属标签。若确认是旧脚本留下的缓存，请手动执行 docker volume rm $1"
}

# 服务器上所有任务的构建与重负载测试排队执行，合计不超过 2 核 3 GB。
# 只在真正构建和测试时持锁；拉取镜像、等待容器就绪、传输文件都在锁外。
# 主机级的锁由所有根目录共用；根目录下的锁用于与旧版脚本互斥，固定先取它。
lock_build() {
  pull_images
  exec 9>>"$root/.build.lock" 8>>"$locks/build.lock"
  wait_lock 9 "等待其他构建完成……"
  wait_lock 8 "等待其他根目录的构建完成……"
  set_limits 2 3g
}
wait_lock() { # 描述符 提示；排队期间放开步骤锁，允许被接管，轮到后若已被接管就不再继续
  flock -n "$1" || { echo "$2"; flock -u 5; flock "$1"; flock 5; }
  check_run
}
unlock_build() { exec 9>&- 8>&-; }

# 校验、格式化等轻量步骤另用一把锁，不与构建互相等待。
lock_light() {
  pull_images
  exec 6>>"$root/.light.lock" 4>>"$locks/light.lock"
  wait_lock 6 "等待其他轻量步骤完成……"
  wait_lock 4 "等待其他根目录的轻量步骤完成……"
  set_limits 0.5 512m
  npm_cache=npm-light
}
unlock_light() { exec 6>&- 4>&-; npm_cache=npm; }

set_limits() { limits=(--cpus "$1" --memory "$2" --memory-swap "$2"); }

pull_images() {
  local i
  for i in "$go_image" "$node_image"; do
    docker image inspect "$i" >/dev/null 2>&1 || docker pull -q "$i"
  done
}

# Go 与 Node 的下载缓存由所有任务共用。npx 的目录不支持并发安装，两把锁各用一个。
npm_cache=npm

in_go() {
  docker run --rm --name "$prefix-go" "${labels[@]}" "${limits[@]}" \
    -v zfrp-gocache:/cache -e GOCACHE=/cache/build -e GOMODCACHE=/cache/mod -e CGO_ENABLED=0 \
    -v "$src:/src" -w /src/backend "$go_image" sh -euc "$1"
}

in_node() { # node_modules 放在卷里，不写入源码目录
  ensure_volume "$prefix-web"
  docker run --rm --name "$prefix-node" "${labels[@]}" "${limits[@]}" \
    -v "$prefix-web:/work" -v zfrp-nodecache:/cache -e npm_config_cache=/cache/$npm_cache -e npm_config_update_notifier=false -e CI=true \
    -v "$src:/src" -w /work "$node_image" sh -euc "
      pnpm() { npx -y pnpm@$pnpm_version \"\$@\"; }
      gen_types() { npx -y -p typescript@5.9.3 -p openapi-typescript@7.13.0 openapi-typescript /src/api/openapi.yaml -o \"\$1\"; }
      mkdir -p web; find web -mindepth 1 -maxdepth 1 ! -name node_modules -exec rm -rf {} +; cp -r /src/web/. web/
      $1"
}

# ---------- 镜像构建器 ----------

# buildx 不能给构建器加标签，因此创建成功后记录它的容器 ID，之后凭 ID 确认仍是原物。
builder_id() { docker container inspect -f '{{.Id}}' "buildx_buildkit_${builder}0" 2>/dev/null; }

own_builder() {
  local id
  [ -s "$dir/builder" ] && id=$(builder_id) && [ "$id" = "$(cat "$dir/builder")" ]
}

ensure_builder() {
  if own_builder; then return; fi
  if docker buildx inspect "$builder" >/dev/null 2>&1 || builder_id >/dev/null ||
    docker volume inspect "buildx_buildkit_${builder}0_state" >/dev/null 2>&1; then
    fail "构建器 $builder 已存在，但无法证明属于本任务。若确认是旧脚本留下的，请手动执行 docker buildx rm $builder"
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
  ZFRP_IMAGE=$image ZFRP_BIND=127.0.0.1:$(cat "$dir/port") ZFRP_TEST_OWNER=$owner \
    docker compose -p "$prefix" -f "$dir/panel/compose.yaml" -f "$dir/panel/compose.test.yaml" "$@"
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
  local id
  id=$(compose ps -aq panel)
  [ -n "$id" ] || fail "面板没有启动，请先执行 up"
  [ "$(label_of container "$id")" = "$owner" ] || fail "面板容器不属于本任务"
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
  [[ $addr == 127.0.0.1:* ]] || fail "面板没有只绑定本机：$addr"
  expect /healthz 200 ok
  expect /readyz 200 ready
  expect / 200 '<div id="app">'
  expect /tunnels 200 '<div id="app">'
  expect /api/v1/auth/setup 501 not_implemented
  expect /api/v1/nodes 501 not_implemented
  expect /api/v1/none 404 not_found
  asset=$(curl -sS "http://$addr/" | grep -o '/assets/[^"]*\.js' | head -1)
  [ -n "$asset" ] || fail "首页没有引用脚本"
  expect "$asset" 200 ''
  docker restart "$id" >/dev/null
  wait_healthy
  runs=$(docker logs "$id" 2>&1 | grep -o '"migrations_applied":[0-9]*' | cut -d: -f2 | xargs)
  echo "各次启动执行的迁移数：$runs"
  # 首次的数量取决于是否从空数据开始（先执行 down 即可），重启后必须为 0。
  [[ $runs =~ ^[0-9]+(\ 0)+$ ]] || fail "重启后不应再次执行迁移"
}

down() {
  remove_owned container "$prefix-panel-1"
  remove_owned network "${prefix}_default"
  remove_owned volume "${prefix}_data"
}

clean() {
  down
  stop_temp
  remove_owned volume "$prefix-web"
  remove_owned image "$image"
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
  in_go 'test -z "$(gofmt -l .)" || { echo "以下文件未格式化："; gofmt -l .; exit 1; }
    go mod tidy -diff
    go vet ./...
    go build ./...
    go test ./...'
}

check_web() {
  in_node 'cd web; pnpm install --frozen-lockfile --store-dir /cache/pnpm; npm run type-check; npm run build'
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
  unlock_build
  echo "-- backend"; cat "$dir/backend.log"
  echo "-- web"; cat "$dir/web.log"
  return "$rc"
}

# ---------- 自检 ----------

# 在独立的临时根目录中建立名称相近的几个任务，清理其中一个，确认其余不受影响。
selftest() {
  local self=$src/deploy/test/steps.sh base=$dir/selftest a b o1 o2 r t kind bad=0
  [ -f "$self" ] || fail "缺少源码"
  o1=$(printf 1%.0s {1..32}) o2=$(printf 2%.0s {1..32}) r=$(printf a%.0s {1..16})
  a=st$(od -An -N3 -tx1 /dev/urandom | tr -d ' \n')
  remove_tree selftest
  mkdir "$base"
  call() { bash "$self" "$@" </dev/null; }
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
    docker volume create --label zfrp.owner="$b" "zfrp-${t}-web" >/dev/null
    docker volume create --label zfrp.owner="$b" "zfrp-${t}_data" >/dev/null
    docker network create --label zfrp.owner="$b" "zfrp-${t}_default" >/dev/null
    for kind in panel-1 go; do
      docker create --name "zfrp-$t-$kind" --label zfrp.owner="$b" --network none "$node_image" true >/dev/null
    done
  done
  printf %s "$r" >"$locks/$a.run"
  # 名称与本任务完全相同、但归属不同的资源也不能删除。
  docker create --name "zfrp-$a-node" --label zfrp.owner="$o2" --network none "$node_image" true >/dev/null

  refuse "归属不同的清理" 另一个工作区 clean "$base/root" "$a" "$o2" "$r"
  refuse "未持有任务锁的清理" 失去任务锁 clean "$base/root" "$a" "$o1" "$(printf b%.0s {1..16})"
  call clean "$base/root" "$a" "$o1" "$r" >/dev/null

  gone "本任务目录" test -e "$base/root/$a"
  gone "本任务容器" docker container inspect "zfrp-$a-go"
  gone "本任务卷" docker volume inspect "zfrp-$a-web"
  gone "本任务网络" docker network inspect "zfrp-${a}_default"
  keep "同名但归属不同的容器" docker container inspect "zfrp-$a-node"
  keep "根目录外的同名目录" test -d "$base/other/$a/src"
  for t in "$a-panel" "$a-go" "$a-web" "${a}x"; do
    keep "$t 的目录" test -f "$base/root/$t/.zfrp-task"
    keep "$t 的卷与网络" docker volume inspect "zfrp-$t-web" "zfrp-${t}_data"
    keep "$t 的网络" docker network inspect "zfrp-${t}_default"
    keep "$t 的容器" docker container inspect "zfrp-$t-panel-1" "zfrp-$t-go"
  done

  # 名称完全相同、但属于别人的资源：up、image 不能使用或替换，clean 不能删除。
  local f=${a}f r2 before after
  r2=$(printf c%.0s {1..16})
  call open "$base/root" "$f" "$o1" "$r"
  printf %s "$r" >"$locks/$f.run"
  foreign() {
    docker inspect -f '{{.Id}} {{.Created}}' "zfrp-$f-panel-1" "buildx_buildkit_zfrp-$f-builder0"
    docker image inspect -f '{{.Id}}' "zfrp-$f:test"
    docker volume inspect -f '{{.CreatedAt}} {{.Labels}}' "zfrp-${f}_data"
    docker network inspect -f '{{.Id}}' "zfrp-${f}_default"
  }
  docker network create "zfrp-${f}_default" >/dev/null
  refuse "启动时使用同名异主的网络" "network zfrp-${f}_default 已存在" up "$base/root" "$f" "$o1" "$r"
  docker volume create --label zfrp.owner="$o2" "zfrp-${f}_data" >/dev/null
  docker create --name "zfrp-$f-panel-1" --label zfrp.owner="$o2" --network none "$node_image" true >/dev/null
  refuse "启动时重建同名异主的容器" "container zfrp-$f-panel-1 已存在" up "$base/root" "$f" "$o1" "$r"
  docker create --name "buildx_buildkit_zfrp-$f-builder0" --network none "$node_image" true >/dev/null
  refuse "使用同名异主的构建器" "无法证明属于本任务" image "$base/root" "$f" "$o1" "$r"
  touch "$base/root/$f/builder" # 旧脚本在创建之前就留下的标记，不能证明归属
  refuse "只凭空标记使用构建器" "无法证明属于本任务" image "$base/root" "$f" "$o1" "$r"
  docker tag "$node_image" "zfrp-$f:test"
  refuse "覆盖同名异主的镜像" "image zfrp-$f:test 已存在" image "$base/root" "$f" "$o1" "$r"

  # 被接管的旧调用不能发布源码，也碰不到新调用的快照。
  call sync-begin "$base/root" "$f" "$o1" "$r"
  printf %s "$r2" >"$locks/$f.run"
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

  # 收尾：名称含随机串，都是上面刚创建的。
  docker container rm "zfrp-$a-node" "zfrp-$f-panel-1" "buildx_buildkit_zfrp-$f-builder0" >/dev/null
  docker image rm "zfrp-$f:test" >/dev/null # 只去掉标签，镜像本身仍有原标签
  docker volume rm "zfrp-${f}_data" >/dev/null
  docker network rm "zfrp-${f}_default" >/dev/null
  for t in "$a-panel" "$a-go" "$a-web" "${a}x"; do
    printf %s "$r" >"$locks/$t.run"
    call clean "$base/root" "$t" "$o2" "$r" >/dev/null
  done
  for t in "$a" "$a-link" "$a-panel" "$a-go" "$a-web" "${a}x" "$f"; do rm -f -- "$locks/$t.step"; done
  [ -z "$(docker ps -aq --filter "name=zfrp-$a"; docker volume ls -q --filter "name=zfrp-$a"; docker network ls -q --filter "name=zfrp-$a")" ] ||
    { echo "错误：自检残留了 Docker 资源"; bad=1; }
  remove_tree selftest
  [ "$bad" = 0 ] || fail "自检未通过"
  echo "自检通过"
}

# ---------- 入口 ----------

main() {
  step=$1 root=$2 task=$3 owner=$4 run=$5 want_port=${6:-}
  check_args
  dir=$root/$task prefix=zfrp-$task
  src=$dir/src.$run # 每次调用使用自己的源码快照
  builder=$prefix-builder image=$prefix:test
  labels=(--label "zfrp.task=$task" --label "zfrp.owner=$owner")

  if [ "$step" = init ]; then init_root; return; fi
  check_root
  case $step in
    open) open_task; return ;;
    claim) claim_task; return ;;
  esac
  # 连接中断会让写输出失败。忽略 SIGPIPE，使脚本走正常的退出流程，在仍持有各把锁时停掉未结束的临时容器。
  trap '' PIPE
  lock_step
  check_task
  check_run
  trap 'stop_temp >/dev/null 2>&1 || true' EXIT

  case $step in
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
      docker buildx build --builder "$builder" --load "${labels[@]}" -t "$image" -f "$src/deploy/Dockerfile" "$src"
      unlock_build
      docker image inspect -f '镜像大小：{{.Size}} 字节' "$image"
      docker run --rm --name "$prefix-version" "${labels[@]}" "$image" version
      ;;
    up)
      require_own container "$prefix-panel-1"
      require_own network "${prefix}_default"
      require_own volume "${prefix}_data"
      require_own image "$image"
      assign_port
      remove_tree panel # 与源码分开存放，之后的同步不影响运行中的面板
      mkdir "$dir/panel"
      cp "$src/deploy/compose.yaml" "$src/deploy/test/compose.test.yaml" "$dir/panel/"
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
