#!/bin/sh
# ZFrp agent 安装脚本。由面板提供，不含任何凭证。
# 重复运行即升级；提供新的注册码可让已吊销的节点重新接入。
set -eu

usage() {
  cat <<'EOF'
用法：
  install.sh --panel <面板地址> --enroll           接入面板，在终端中提示输入注册码
  install.sh --panel <面板地址>                    升级，保留原有凭证；首次安装时等同于加了 --enroll
  install.sh --uninstall [--purge]                 卸载；--purge 同时删除凭证与 frp 配置

自动化安装时，可用 --code-file <文件> 或环境变量 ZFRP_ENROLL_CODE 提供注册码。
注册码不能作为参数传入，否则会出现在进程列表与命令历史中。
面板地址为 http:// 时须加 --allow-insecure，凭证与程序会明文传输。

环境变量 DESTDIR：只把文件安装到该目录下，不注册服务。
EOF
}

die() { echo "错误：$*" >&2; exit 1; }

program_version() {
  output=$("$1" version) || return 1
  case $output in 'zfrp '*) output=${output#zfrp }; printf '%s\n' "${output%% *}" ;; *) return 1 ;; esac
}

# 比较 SemVer（前缀 v 可选、忽略构建元数据）；拒绝无法判断的升级。
# dev 是源码构建的默认值，只能覆盖 dev，不得覆盖带版本号的安装。
version_allows() {
  awk -v old="$1" -v new="$2" '
    function parse(v, a,    p,n,i,t) {
      sub(/^v/, "", v)
      if (v !~ /^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?(\+[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$/) return 0
      sub(/\+.*/, "", v)
      p = index(v, "-")
      if (p) { t = substr(v, p+1); v = substr(v, 1, p-1) }
      split(v, a, /\./)
      if (p) {
        n = split(t, ids, /\./)
        for (i=1; i<=n; i++) { if (ids[i] ~ /^0[0-9]+$/) return 0; a[i+3] = ids[i] }
      }
      for (i=1; i<=3; i++) if (a[i] ~ /^0[0-9]+$/) return 0
      return 3+n
    }
    function cmp(a,b) { return (a == b) ? 0 : ((a > b) ? 1 : -1) }
    function num(a,b) { return length(a) == length(b) ? cmp("x" a, "x" b) : cmp(length(a), length(b)) }
    BEGIN {
      if (new == "dev") exit (old != "dev")
      nb = parse(new,b); if (!nb) exit 1
      if (old == "dev") exit 0
      na = parse(old,a); if (!na) exit 1
      for (i=1; i<=3; i++) { d = num(b[i],a[i]); if (d) exit (d < 0) }
      if (na == 3 || nb == 3) exit (nb != 3)
      for (i=4; i<=na && i<=nb; i++) {
        x = a[i] ~ /^[0-9]+$/; y = b[i] ~ /^[0-9]+$/
        d = x && y ? num(b[i],a[i]) : (x != y ? cmp(x,y) : cmp("x" b[i], "x" a[i]))
        if (d) exit (d < 0)
      }
      exit (nb < na)
    }' </dev/null
}

# v235 有 StateDirectory=，但尚不会将旧版服务的真实目录移入 private；v236 起由 systemd 迁移。
migrate_systemd_235() {
  private_root=$(dirname "$private_state")
  if [ ! -e "$private_root" ] && [ ! -L "$private_root" ]; then
    mkdir -m 0700 "$private_root" || die "无法创建 $private_root"
  fi
  [ ! -L "$private_root" ] && [ -d "$private_root" ] &&
    [ "$(stat -c '%u:%g:%a' "$private_root")" = 0:0:700 ] || die "$private_root 必须是 root:root 所有的 0700 真实目录"
  # 不允许 mv 在跨文件系统时退化为逐个复制文件。
  state_identity=$(stat -c '%d:%i' "$state") || die "无法读取旧状态目录"
  [ "${state_identity%%:*}" = "$(stat -c %d "$private_root")" ] || die "旧状态目录与 private 不在同一文件系统，已保留原目录"

  for old_file in "$bin" "$conf/agent.env" "$unit"; do
    if [ -e "$old_file" ] || [ -L "$old_file" ]; then
      stat -c '%d:%i' "$old_file" >"$tmp/inode-${old_file##*/}"
      cp -a "$old_file" "$tmp/old-${old_file##*/}"
    fi
  done
  enabled_state=$(systemctl is-enabled zfrp-agent.service 2>/dev/null) || true
  if [ -z "$enabled_state" ] && [ -f "$unit" ]; then die "无法确定旧服务的开机启用状态，未迁移状态目录"; fi
  if [ "$enabled_state" = enabled ]; then was_enabled=true; fi
  if [ -f "$unit" ] && systemctl is-active --quiet zfrp-agent.service; then
    was_active=true
    # DynamicUser + StateDirectory 在 235 中已能使用正确的链接；旧的静态服务不能穿过 root-only private。
    if systemctl show -p DynamicUser -p StateDirectory zfrp-agent.service | awk '
      /^DynamicUser=yes$/ { dynamic = 1 }
      /^StateDirectory=/ { sub(/^StateDirectory=/, ""); for (i=1; i<=NF; i++) if ($i == "zfrp-agent") state = 1 }
      END { exit !(dynamic && state) }'; then
      old_uses_private=true
    fi
  fi
  rollback235=true
  if [ -f "$unit" ]; then
    systemctl stop zfrp-agent.service || die "未能停止旧服务，未迁移状态目录"
  fi
  # 同时防止前置检查之后出现新的目标（-n 跳过时退出码可能仍为 0）。
  mv -nT "$state" "$private_state" && [ ! -e "$state" ] || die "无法迁移旧状态目录，未覆盖目标"
  ln -sT private/zfrp-agent "$state" || die "无法建立状态目录链接"
}

restore_state_235() {
  if [ ! -L "$private_state" ] && [ "$(stat -c '%d:%i' "$private_state" 2>/dev/null)" = "$state_identity" ]; then
    if [ -L "$state" ] && [ "$(readlink "$state")" = private/zfrp-agent ]; then
      if $old_uses_private; then return 0; fi
      rm "$state" || return 1
    fi
    if [ ! -e "$state" ] && [ ! -L "$state" ]; then
      mv -nT "$private_state" "$state" || return 1
    fi
  fi
  [ ! -L "$state" ] && [ "$(stat -c '%d:%i' "$state" 2>/dev/null)" = "$state_identity" ]
}

install_file_unchanged() {
  before=$tmp/inode-${1##*/}
  if [ -f "$before" ]; then
    [ "$(stat -c '%d:%i' "$1" 2>/dev/null)" = "$(cat "$before")" ]
  else
    [ ! -e "$1" ] && [ ! -L "$1" ]
  fi
}

restore_install_file() {
  if install_file_unchanged "$1"; then return 0; fi
  old_copy=$tmp/old-${1##*/}
  if [ -e "$old_copy" ] || [ -L "$old_copy" ]; then
    cp -aT --remove-destination "$old_copy" "$1"
  else
    rm -f "$1"
  fi
}

rollback_systemd_235() {
  # restart 可能已经把新进程拉起；先停止它，才可恢复文件和目录。
  if $restart_attempted; then systemctl stop zfrp-agent.service || return 1; fi
  enable_restored=true
  if $enable_attempted && ! $was_enabled; then
    # 仅撤销本次 enable 写入的持久启用链接，不移除旧的 runtime 启用。
    systemctl --no-reload disable zfrp-agent.service || enable_restored=false
  fi
  if $bin_attempted; then restore_install_file "$bin" || return 1; fi
  if $env_attempted; then
    restore_install_file "$conf/agent.env" || return 1
    rm -f "$conf/agent.env.new" || echo "未能清理 $conf/agent.env.new，请检查后删除。" >&2
  fi
  if $unit_attempted && ! install_file_unchanged "$unit"; then
    restore_install_file "$unit" || return 1
    systemctl daemon-reload || return 1
  fi
  restore_state_235 || return 1
  if $was_active; then systemctl start zfrp-agent.service || return 1; fi
  $enable_restored
}

cleanup_install() {
  rc=$?
  trap - EXIT
  trap '' HUP INT TERM
  if $rollback235 && ! rollback_systemd_235; then
    echo "无法自动恢复旧服务；请检查 $state、$private_state 和 $tmp 中保留的安装备份。" >&2
  else
    rm -rf "$tmp"
  fi
  if [ -n "$unit_tmp" ]; then rm -f "$unit_tmp"; fi
  exit "$rc"
}

main() { # 整个脚本读完后才开始执行，下载中断时不会只执行前半部分

panel='' enroll=false code=${ZFRP_ENROLL_CODE:-} insecure=false uninstall=false purge=false
while [ $# -gt 0 ]; do
  case $1 in
    --panel) [ $# -ge 2 ] || die "--panel 缺少参数"; panel=${2%/}; shift 2 ;;
    --code-file)
      [ $# -ge 2 ] || die "--code-file 缺少参数"
      code=$(cat "$2") || die "无法读取 $2"
      [ -n "$code" ] || die "$2 是空文件"
      shift 2 ;;
    --enroll) enroll=true; shift ;;
    --allow-insecure) insecure=true; shift ;;
    --uninstall) uninstall=true; shift ;;
    --purge) purge=true; shift ;;
    -h | --help) usage; exit 0 ;;
    *) usage >&2; die "未知参数 $1" ;;
  esac
done

root=${DESTDIR:-}
bin=$root/usr/local/bin/zfrp
conf=$root/etc/zfrp-agent
unit=$root/etc/systemd/system/zfrp-agent.service
state=$root/var/lib/zfrp-agent
private_state=$root/var/lib/private/zfrp-agent

[ -n "$root" ] || [ "$(id -u)" = 0 ] || die "请使用 root 运行（例如 sudo）"
systemd=false
if [ -z "$root" ] && [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then systemd=true; fi

if $uninstall; then
  if $systemd && [ -f "$unit" ]; then systemctl disable --now zfrp-agent.service; fi
  rm -f "$unit" "$bin" "$conf/agent.env"
  if [ -d "$conf" ]; then rmdir "$conf" 2>/dev/null || true; fi
  if $systemd; then systemctl daemon-reload; fi
  if $purge; then
    rm -rf "$state" "$private_state" # DynamicUser 的 StateDirectory 实际路径
    echo "已卸载，并删除了凭证与配置。"
  else echo "已卸载。凭证与配置保留在 $state，用 --uninstall --purge 可一并删除。"; fi
  exit 0
fi

systemd_version=0
if $systemd; then
  systemd_version=$(systemctl --version | awk 'NR == 1 && $1 == "systemd" { print $2 }')
  case $systemd_version in '' | *[!0-9]*) die "无法确定 systemd 的版本" ;; esac
  [ "$systemd_version" -ge 235 ] || die "安装要求 systemd 235 或更高版本，请先升级 systemd"
fi

# 这些值会写入环境文件，只接受不需要转义的字符。
[ -n "$panel" ] || { usage >&2; die "缺少 --panel"; }
case $panel in *[!][A-Za-z0-9:/._~%-]*) die "面板地址含有不支持的字符" ;; esac
case $panel in
  https://?*) proto='=https' ;;
  http://?*) proto='=http'; $insecure || die "面板地址使用 http:// 会明文传输凭证；如确需使用，请加 --allow-insecure" ;;
  *) die "面板地址必须以 https:// 开头" ;;
esac
[ "$(uname -s)" = Linux ] || die "目前只支持在 Linux 上自动安装"
case $(uname -m) in
  x86_64 | amd64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  armv7* | armv6*) arch=arm ;;
  *) die "不支持的处理器架构 $(uname -m)" ;;
esac

[ -f "$state/identity.json" ] || enroll=true
if $enroll && [ -z "$code" ]; then
  # 标准输入是脚本本身，因此从终端读取，且不回显。
  (: </dev/tty) 2>/dev/null || die "没有终端可以输入注册码，请使用 --code-file 或环境变量 ZFRP_ENROLL_CODE"
  trap 'stty echo </dev/tty' EXIT
  trap 'exit 1' HUP INT TERM
  stty -echo </dev/tty
  printf '注册码（输入时不显示）：' >/dev/tty
  read -r code </dev/tty || code=''
  stty echo </dev/tty
  trap - EXIT
  echo >/dev/tty
  [ -n "$code" ] || die "没有输入注册码"
fi
case $code in *[!A-Za-z0-9_-]*) die "注册码格式不正确" ;; esac

mkdir -p "$(dirname "$bin")" "$(dirname "$unit")"
umask 077
tmp=$(mktemp -d "$(dirname "$bin")/.zfrp-install.XXXXXX")
unit_tmp=''
rollback235=false was_enabled=false was_active=false old_uses_private=false
bin_attempted=false env_attempted=false unit_attempted=false enable_attempted=false restart_attempted=false
trap cleanup_install EXIT
trap 'exit 1' HUP INT TERM

url=$panel/api/v1/agent/download/linux/$arch
echo "正在下载 $url"
# 不接受任何跳转：程序会以 root 运行，只能来自面板本身。
if command -v curl >/dev/null 2>&1; then
  status=$(curl -fsS --proto "$proto" --connect-timeout 10 --max-time 120 --retry 3 --retry-max-time 120 -D "$tmp/headers" -o "$tmp/zfrp" -w '%{http_code}' "$url") || die "下载失败"
elif wget_help=$(wget --help 2>&1) && printf '%s\n' "$wget_help" | grep -q -- --max-redirect; then
  wget_download() {
    if [ "$proto" = '=https' ] && printf '%s\n' "$wget_help" | grep -q -- --https-only; then
      set -- --https-only "$@"
    fi
    wget --max-redirect=0 --timeout=30 --tries=3 "$@" -S -O "$tmp/zfrp" "$url"
  }
  failed=false
  wget_download 2>"$tmp/headers" || failed=true
  status=$(awk '$1 ~ /^HTTP\// { if (s == "" || $2 != 200) s = $2 } END { print s }' "$tmp/headers")
  case $status in 3??) ;; *) if $failed; then cat "$tmp/headers" >&2; die "下载失败"; fi ;; esac
else
  die "需要 curl 或 GNU wget"
fi
case $status in
  200) ;;
  3??) die "面板返回了跳转（HTTP $status），已拒绝。请检查面板地址" ;;
  *) die "下载失败（HTTP $status）" ;;
esac
want=$(tr -d '\r' <"$tmp/headers" | awk 'tolower($1) == "x-checksum-sha256:" { print $2 }' | tail -n 1)
got=$(sha256sum "$tmp/zfrp" | awk '{ print $1 }')
[ -n "$want" ] || die "面板没有返回校验值"
[ "$want" = "$got" ] || die "校验值不符，下载内容可能不完整"
chmod 0755 "$tmp/zfrp"
new_version=$(program_version "$tmp/zfrp") || die "无法读取下载程序的版本"
old_version=dev
if [ -e "$bin" ]; then old_version=$(program_version "$bin") || die "无法读取已安装程序的版本"; fi
LC_ALL=C version_allows "$old_version" "$new_version" || die "拒绝降级或无法比较版本：$old_version → $new_version"
printf 'ZFrp 版本：%s\n' "$new_version"

mkdir -p "$conf"
chmod 0700 "$conf"
write_env() { # 参数：注册码，可为空
  {
    echo "ZFRP_PANEL_URL=$panel"
    if [ -n "$1" ]; then echo "ZFRP_ENROLL_CODE=$1"; fi
    if $insecure; then echo "ZFRP_ALLOW_INSECURE=true"; fi
  } >"$conf/agent.env.new"
  mv -f "$conf/agent.env.new" "$conf/agent.env"
}

unit_tmp=$(mktemp "${unit}.XXXXXX")
cat >"$unit_tmp" <<'EOF'
[Unit]
Description=ZFrp agent
Wants=network-online.target
After=network-online.target

[Service]
EnvironmentFile=/etc/zfrp-agent/agent.env
ExecStart=/usr/local/bin/zfrp agent
DynamicUser=true
User=zfrp-agent
StateDirectory=zfrp-agent
# 用于 frps 监听低位端口，不授予其他 capability。
CapabilityBoundingSet=CAP_NET_BIND_SERVICE
AmbientCapabilities=CAP_NET_BIND_SERVICE
ProtectSystem=strict
ProtectHome=true
PrivateTmp=true
StateDirectoryMode=0700
Restart=on-failure
RestartSec=5
# 78：没有有效的注册码，重启无济于事。
RestartPreventExitStatus=78
KillMode=mixed
TimeoutStopSec=45
LimitNOFILE=1048576
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
EOF
chmod 0644 "$unit_tmp"

if $systemd && [ -d "$state" ] && [ ! -L "$state" ]; then
  if [ -e "$private_state" ] || [ -L "$private_state" ]; then
    die "公开与 private 状态目录同时存在，已保留两份数据；请核对备份后再升级"
  fi
  if [ "$systemd_version" -eq 235 ]; then migrate_systemd_235; fi
fi
bin_attempted=true
mv -f "$tmp/zfrp" "$bin" # 同一文件系统内改名，不影响正在运行的旧程序
env_attempted=true
write_env "$code"
unit_attempted=true
mv -fT "$unit_tmp" "$unit" # 同一目录内原子替换

if $systemd; then
  systemctl daemon-reload
  enable_attempted=true
  systemctl enable zfrp-agent.service
  restart_attempted=true
  systemctl restart zfrp-agent.service
  rollback235=false
  if [ -n "$code" ]; then
    # 接入成功后，identity.json 中有该注册码的哈希，且没有进行中的注册；此时配置中不必再保留注册码。
    used=$(printf %s "$code" | sha256sum | awk '{ print $1 }')
    n=0
    until grep -qs "\"code_sha256\":\"$used\"" "$state/identity.json" && ! grep -q '"enrolling"' "$state/identity.json"; do
      n=$((n + 1))
      [ $n -le 30 ] || die "程序已安装，但 30 秒内没有接入面板。请自行清理 $conf/agent.env 中的 ZFRP_ENROLL_CODE。查看原因：journalctl -u zfrp-agent -n 20"
      sleep 1
    done
    write_env ''
    echo "已接入面板。"
  fi
  echo "安装完成。查看日志：journalctl -u zfrp-agent -f"
else
  echo "程序已安装到 $bin。未检测到 systemd，请自行以下列方式运行："
  echo "  set -a; . $conf/agent.env; set +a; $bin agent"
  if [ -n "$code" ]; then echo "非 systemd 安装不会自动清理；接入后请自行从 $conf/agent.env 删除 ZFRP_ENROLL_CODE。"; fi
fi
}

main "$@"
