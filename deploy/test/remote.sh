#!/usr/bin/env bash
# 在测试服务器上生成、检查、构建。本机只负责同步文件。
# 用法见 docs/plan.md，或直接运行查看。
set -euo pipefail

cd "$(dirname "$0")/../.."
steps="gen fmt backend web api check image up smoke logs down clean"

usage() {
  cat >&2 <<EOF
用法：deploy/test/remote.sh <步骤>...

  gen      生成 go.sum、前端 lockfile、接口类型，并拷回本地
  fmt      用 gofmt 格式化后端，并把改动的文件拷回本地
  backend  Go 格式、vet、构建、测试
  web      前端类型检查与构建
  api      校验 openapi.yaml，并检查接口类型是否最新
  check    依次执行 api、backend、web
  image    构建镜像
  up       启动面板（服务器 127.0.0.1:27080）
  smoke    冒烟测试：健康检查、首页、501、重启后重复迁移
  logs     查看面板日志
  down     停止面板并删除测试数据
  clean    删除本任务在服务器上的全部内容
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

task=${task_override:-${ZFRP_TEST_TASK:-$(git branch --show-current)}}
task=$(printf %s "$task" | sed 's|.*/||' | tr 'A-Z_.' 'a-z--')
[[ $task =~ ^[a-z0-9][a-z0-9-]{0,39}$ ]] || { echo "任务名无效：$task" >&2; exit 1; }
[[ $ZFRP_TEST_ROOT =~ ^/[A-Za-z0-9._/-]+$ ]] || { echo "ZFRP_TEST_ROOT 必须是不含空格的绝对路径" >&2; exit 1; }
dir=$ZFRP_TEST_ROOT/$task

remote() {
  ssh -i "$ZFRP_TEST_KEY" -o IdentitiesOnly=yes -o BatchMode=yes -o ConnectTimeout=15 \
    -p "$ZFRP_TEST_PORT" "$ZFRP_TEST_USER@$ZFRP_TEST_HOST" "$@"
}

sync_up() {
  # macOS 自带的 tar 会附加扩展属性，需要关闭。
  local tar_flags=()
  if tar --version | grep -q bsdtar; then tar_flags=(--no-xattrs --no-mac-metadata); fi
  # 只发送 Git 已跟踪和未忽略的文件，.env、密钥不会离开本机。
  git ls-files -co --exclude-standard -z |
    while IFS= read -r -d '' f; do [ -f "$f" ] && printf '%s\0' "$f"; done |
    tar ${tar_flags[@]+"${tar_flags[@]}"} --null -T - -czf - |
    remote "set -e; mkdir -p '$dir'; cd '$dir'; rm -rf src.new; mkdir src.new; tar -xzf - -C src.new; rm -rf src; mv src.new src"
}

synced=
for step in "$@"; do
  if [ "$step" != clean ] && [ -z "$synced" ]; then sync_up; synced=1; fi
  echo "== $step ($task)"
  if [ "$step" = clean ]; then
    # clean 可能在源码目录已不存在时执行，因此从本机传入脚本。
    remote "bash -s -- clean '$ZFRP_TEST_ROOT' '$task'" <deploy/test/steps.sh
    synced=
    continue
  fi
  remote "bash '$dir/src/deploy/test/steps.sh' $step '$ZFRP_TEST_ROOT' '$task'"
  if [ "$step" = gen ]; then
    remote "tar -C '$dir/src' -czf - backend/go.mod backend/go.sum web/pnpm-lock.yaml web/src/api/schema.d.ts" | tar -xzf -
  elif [ "$step" = fmt ]; then
    remote "cd '$dir/src' && [ ! -s ../fmt.list ] || tar -czf - -T ../fmt.list" | { tar -xzf - 2>/dev/null || true; }
  fi
done
