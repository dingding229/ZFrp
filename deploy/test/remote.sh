#!/usr/bin/env bash
# 在测试服务器上生成、检查、构建。本机只负责同步文件。
# 用法见 docs/plan.md，或直接运行查看。
set -euo pipefail

{ # 整体读入后再执行，运行期间更新脚本文件不会影响本次调用

cd "$(dirname "$0")/../.."
steps="init claim gen fmt backend web api check image image-platforms install-smoke install-smoke-hub image-init-smoke ip-smoke ip-smoke-hub up smoke logs down clean selftest o6-fmt o6-build o6-profile o6-scale o6-quick o6-short o6-soak o6-status o6-wait o6-report o6-stop"

usage() {
  cat >&2 <<EOF
用法：deploy/test/remote.sh <步骤>...

  init     首次使用：在服务器上创建专用根目录（必须不存在或为空）
  claim    认领服务器上已有、但没有归属标记的本任务目录
  gen      生成 go.sum、前端 lockfile、接口类型，并拷回本地
  fmt      用 gofmt 格式化后端，并把改动的文件拷回本地
  backend  Go 格式、vet、构建、测试
  web      前端类型检查与构建
  api      校验 openapi.yaml，并检查接口类型是否最新
  check    api、backend、web 全部执行，后两者并行
  image    构建镜像
  image-platforms 构建并检查 amd64/arm64 OCI 镜像，不运行异构架构
  install-smoke-hub 使用已发布镜像验证安装、持久化和命名卷迁移
  install-smoke 验证面板和 agent 安装；设 ZFRP_TEST_BASELINE=<旧提交> 可验证升级
  image-init-smoke 验证发布镜像升级兼容、容器能力和真实 frp 隧道
  ip-smoke 使用本地测试镜像验证内网 IP 访问
  ip-smoke-hub 用已发布镜像及 Chromium 验证内网 IP 访问
  up       启动面板，端口自动分配，只绑定服务器的 127.0.0.1
  smoke    冒烟测试：健康检查、首页、501、重启后重复迁移
  logs     查看面板日志
  down     停止面板与测试设备，保留绑定目录中的数据
  clean    删除本任务在服务器上的全部内容
  selftest 检查清理的边界：不会影响名称相近的其他任务
  o6-fmt / o6-build   服务器格式化 / 构建规模测试专用程序
  o6-scale           运行规模测试并输出结果；先执行 image、o6-build
  o6-profile         分析本次规模测试的面板空闲 CPU 剖析（在服务器执行）
  o6-quick           运行 3 分钟混合冒烟；先执行 image、o6-build
  o6-short / o6-soak  启动 30 分钟 / 24 小时混合连续运行；先执行 image、o6-build
  o6-status          查看运行状态与最近采样
  o6-wait            等待容器自然结束并输出报告，不取消正在运行的测试
  o6-report          下载报告（不含数据库与凭证）至 tests/load/results/
  o6-stop            删除本次负载测试容器和数据；请先下载报告
EOF
  exit 2
}

[ $# -gt 0 ] || usage
for s in "$@"; do case " $steps " in *" $s "*) ;; *) usage ;; esac; done

env_file=${ZFRP_TEST_ENV:-deploy/test/.env}
[ -f "$env_file" ] || { echo "缺少 $env_file，请参考 deploy/test/.env.example" >&2; exit 1; }
task_override=${ZFRP_TEST_TASK:-}
# shellcheck disable=SC1090
. "$env_file"
: "${ZFRP_TEST_HOST:?}" "${ZFRP_TEST_PORT:?}" "${ZFRP_TEST_USER:?}" "${ZFRP_TEST_KEY:?}" "${ZFRP_TEST_ROOT:?}"
root=$ZFRP_TEST_ROOT

task=${task_override:-${ZFRP_TEST_TASK:-}}
if [ -z "$task" ]; then
  # 分支名末段便于辨认，完整分支名的哈希保证不同分支不会得到相同的名称。
  branch=$(git branch --show-current)
  [ -n "$branch" ] || { echo "当前不在分支上，请设置 ZFRP_TEST_TASK" >&2; exit 1; }
  slug=$(printf %s "${branch##*/}" | tr 'A-Z' 'a-z' | tr -c 'a-z0-9' '-' | sed 's/^-*//' | cut -c1-24)
  task=${slug:-task}-$(printf %s "$branch" | git hash-object --stdin | cut -c1-8)
fi
# 服务器端会再次检查；这里先拦下会破坏命令行的字符。
[[ $task =~ ^[a-z0-9][a-z0-9-]{0,39}$ ]] || { echo "任务名无效：$task" >&2; exit 1; }
[[ $root =~ ^/[A-Za-z0-9._/-]+$ ]] || { echo "ZFRP_TEST_ROOT 必须是不含空格的绝对路径" >&2; exit 1; }

# 每个 worktree 一个随机标识，保存在 Git 目录中，不会提交。
owner_file=$(git rev-parse --absolute-git-dir)/zfrp-test-owner
if [ ! -s "$owner_file" ]; then od -An -N16 -tx1 /dev/urandom | tr -d ' \n' >"$owner_file"; fi
owner=$(cat "$owner_file")
[[ $owner =~ ^[0-9a-f]{32}$ ]] || { echo "$owner_file 内容无效" >&2; exit 1; }
locks=/run/lock/zfrp-test # 与 steps.sh 一致
run=$(od -An -N8 -tx1 /dev/urandom | tr -d ' \n')
dir=$root/$task

remote() {
  ssh -i "$ZFRP_TEST_KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 \
    -o ServerAliveInterval=30 -p "$ZFRP_TEST_PORT" "$ZFRP_TEST_USER@$ZFRP_TEST_HOST" "$@"
}

on_server() { # 始终执行本机这一份脚本，不依赖服务器上的副本
  remote "bash -s -- $1 '$root' '$task' '$owner' '$run' '${ZFRP_TEST_PANEL_PORT:-}'" <deploy/test/steps.sh
}

# 同一任务互斥：用一条保持打开的连接持有锁，直到本脚本退出，覆盖同步、执行、拷回与清理。
# 该连接意外中断后其他调用可以接管，但要等正在执行的步骤结束（步骤锁，见 steps.sh）才更换调用标识。
holder= tmp=
release() {
  { exec 8>&-; } 2>/dev/null || true
  [ -z "$holder" ] || wait "$holder" 2>/dev/null || true
  [ -z "$tmp" ] || rm -rf "$tmp"
}
trap release EXIT
acquire() {
  tmp=$(mktemp -d)
  mkfifo "$tmp/hold"
  remote "exec 9>>'$locks/$task.lock' 8>>'$locks/$task.step'; flock -n 9 || { echo busy; exit 1; }
    flock -n 8 || { echo waiting; flock 8; }
    printf %s '$run' >'$locks/$task.run'; exec 8>&-; echo locked; cat >/dev/null" <"$tmp/hold" >"$tmp/state" &
  holder=$!
  exec 8>"$tmp/hold"
  local waiting=
  while :; do
    case $(tail -n 1 "$tmp/state") in
      locked) return ;;
      busy) echo "任务 $task 正在被另一次调用使用" >&2; exit 1 ;;
      waiting) [ -n "$waiting" ] || { waiting=1; echo "等待上一次中断的调用结束当前步骤……"; } ;;
    esac
    kill -0 "$holder" 2>/dev/null || break
    sleep 0.1
  done
  echo "无法取得任务锁" >&2
  exit 1
}

baseline=
if [ -n "${ZFRP_TEST_BASELINE:-}" ]; then
  case " $* " in
    *" install-smoke "*) baseline=$(git rev-parse --verify --end-of-options "${ZFRP_TEST_BASELINE}^{commit}") ;;
  esac
fi

sync_up() {
  # macOS 自带的 tar 会附加扩展属性，需要关闭。
  local tar_flags=()
  if tar --version | grep -q bsdtar; then tar_flags=(--no-xattrs --no-mac-metadata); fi
  on_server sync-begin
  # 只发送 Git 已跟踪和未忽略的文件，.env、密钥不会离开本机。
  git ls-files -co --exclude-standard -z |
    while IFS= read -r -d '' f; do if [ -f "$f" ]; then printf '%s\0' "$f"; fi; done |
    tar ${tar_flags[@]+"${tar_flags[@]}"} --null -T - -czf - |
    remote "tar --no-same-owner -xzf - -C '$dir/stage.$run'"
  if [ -n "$baseline" ]; then
    # 只传已提交的源码，旧版本同样不含本机配置；不切换当前分支。
    git archive "$baseline" | remote "cat >'$dir/stage.$run/deploy/test/o5-baseline.tar'"
  fi
  on_server sync-commit
}

if [ "$1" = init ]; then on_server init; shift; fi
[ $# -gt 0 ] || exit 0
# Read-only status/wait remain available while check or image holds the task lock.
if [ "$#" = 1 ]; then
  case $1 in o6-status | o6-wait) on_server "$1"; exit ;; esac
fi
case $1 in
  claim) on_server claim; shift ;;
  down | clean | logs | o6-status | o6-wait | o6-report | o6-stop) on_server verify ;; # 没有任务标记就退出，不会新建
  *) on_server open ;;
esac
[ $# -gt 0 ] || exit 0
acquire

synced=
for step in "$@"; do
  case $step in
    init | claim) echo "$step 只能放在最前面" >&2; exit 2 ;;
    clean | down | logs | o6-status | o6-wait | o6-report | o6-stop) ;;
    *) if [ -z "$synced" ]; then sync_up; synced=1; fi ;;
  esac
  echo "== $step ($task)"
  case $step in
    o6-report)
      mkdir -p tests/load/results
      remote "bash -s -- o6-report '$root' '$task' '$owner' '$run' ''" <deploy/test/steps.sh |
        tar -C tests/load/results -xzf -
      continue ;;
    *) on_server "$step" ;;
  esac
  case $step in
    o6-fmt) remote "cd '$dir/src.$run' && tar -czf - tests/load/*.go" | tar -xzf - ;;
    gen) remote "tar -C '$dir/src.$run' -czf - backend/go.mod backend/go.sum web/pnpm-lock.yaml web/src/api/schema.d.ts" | tar -xzf - ;;
    fmt) remote "tar -C '$dir/src.$run' -czf - -T '$dir/src.$run/.fmt.list'" | tar -xzf - ;; # 列表为空时得到空归档
    clean)
      synced=
      break
      ;;
  esac
done
exit
}
