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

[ -n "$root" ] || [ "$(id -u)" = 0 ] || die "请使用 root 运行（例如 sudo）"
systemd=false
if [ -z "$root" ] && [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then systemd=true; fi

if $uninstall; then
  if $systemd && [ -f "$unit" ]; then systemctl disable --now zfrp-agent.service; fi
  rm -f "$unit" "$bin" "$conf/agent.env"
  if [ -d "$conf" ]; then rmdir "$conf" 2>/dev/null || true; fi
  if $systemd; then systemctl daemon-reload; fi
  if $purge; then
    rm -rf "$state" "$root/var/lib/private/zfrp-agent" # DynamicUser 的 StateDirectory 实际路径
    echo "已卸载，并删除了凭证与配置。"
  else echo "已卸载。凭证与配置保留在 $state，用 --uninstall --purge 可一并删除。"; fi
  exit 0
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
trap 'rm -rf "$tmp"' EXIT
trap 'exit 1' HUP INT TERM

url=$panel/api/v1/agent/download/linux/$arch
echo "正在下载 $url"
# 不接受任何跳转：程序会以 root 运行，只能来自面板本身。
if command -v curl >/dev/null 2>&1; then
  status=$(curl -fsS --proto "$proto" --connect-timeout 10 --max-time 120 --retry 3 --retry-max-time 120 -D "$tmp/headers" -o "$tmp/zfrp" -w '%{http_code}' "$url") || die "下载失败"
elif wget --help 2>&1 | grep -q -- --max-redirect; then # BusyBox 的 wget 不能禁止跳转，不使用
  failed=false
  wget --max-redirect=0 --timeout=30 --tries=3 -S -O "$tmp/zfrp" "$url" 2>"$tmp/headers" || failed=true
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
mv -f "$tmp/zfrp" "$bin" # 同一文件系统内改名，不影响正在运行的旧程序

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
write_env "$code"

cat >"$unit" <<'EOF'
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
TimeoutStopSec=30
LimitNOFILE=1048576
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
EOF
chmod 0644 "$unit"

if $systemd; then
  systemctl daemon-reload
  systemctl enable zfrp-agent.service
  systemctl restart zfrp-agent.service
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
