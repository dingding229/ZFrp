#!/bin/sh
# ZFrp agent 安装脚本。由面板提供，不含任何凭证。
# 重复运行即升级；提供新的注册码可让已吊销的节点重新接入。
set -eu

usage() {
  cat <<'EOF'
用法：
  install.sh --panel <面板地址> --code <注册码> [--allow-insecure]
  install.sh --panel <面板地址>                    升级，保留原有凭证
  install.sh --uninstall [--purge]                 卸载；--purge 同时删除凭证与 frp 配置

环境变量 DESTDIR：只把文件安装到该目录下，不注册服务。
EOF
}

die() { echo "错误：$*" >&2; exit 1; }

panel='' code=${ZFRP_ENROLL_CODE:-} insecure=false uninstall=false purge=false
while [ $# -gt 0 ]; do
  case $1 in
    --panel) [ $# -ge 2 ] || die "--panel 缺少参数"; panel=${2%/}; shift 2 ;;
    --code) [ $# -ge 2 ] || die "--code 缺少参数"; code=$2; shift 2 ;;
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
  if $purge; then rm -rf "$state"; echo "已卸载，并删除了凭证与配置。"
  else echo "已卸载。凭证与配置保留在 $state，用 --uninstall --purge 可一并删除。"; fi
  exit 0
fi

# 这些值会写入环境文件，只接受不需要转义的字符。
[ -n "$panel" ] || { usage >&2; die "缺少 --panel"; }
case $panel in *[!][A-Za-z0-9:/._~%-]*) die "面板地址含有不支持的字符" ;; esac
case $code in *[!A-Za-z0-9_-]*) die "注册码格式不正确" ;; esac
case $panel in
  https://?*) ;;
  http://?*) $insecure || die "面板地址使用 http:// 会明文传输凭证；如确需使用，请加 --allow-insecure" ;;
  *) die "面板地址必须以 https:// 开头" ;;
esac
[ -n "$code" ] || [ -f "$state/identity.json" ] || die "首次安装需要 --code"

[ "$(uname -s)" = Linux ] || die "目前只支持在 Linux 上自动安装"
case $(uname -m) in
  x86_64 | amd64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  armv7* | armv6*) arch=arm ;;
  *) die "不支持的处理器架构 $(uname -m)" ;;
esac

mkdir -p "$(dirname "$bin")" "$(dirname "$unit")"
umask 077
tmp=$(mktemp -d "$(dirname "$bin")/.zfrp-install.XXXXXX")
trap 'rm -rf "$tmp"' EXIT
trap 'exit 1' HUP INT TERM

url=$panel/api/v1/agent/download/linux/$arch
echo "正在下载 $url"
if command -v curl >/dev/null 2>&1; then
  curl -fsS --retry 3 -D "$tmp/headers" -o "$tmp/zfrp" "$url" || die "下载失败"
elif command -v wget >/dev/null 2>&1; then
  wget -S -O "$tmp/zfrp" "$url" 2>"$tmp/headers" || { cat "$tmp/headers" >&2; die "下载失败"; }
else
  die "需要 curl 或 wget"
fi
want=$(tr -d '\r' <"$tmp/headers" | awk 'tolower($1) == "x-checksum-sha256:" { print $2 }' | tail -n 1)
got=$(sha256sum "$tmp/zfrp" | awk '{ print $1 }')
[ -n "$want" ] || die "面板没有返回校验值"
[ "$want" = "$got" ] || die "校验值不符，下载内容可能不完整"
chmod 0755 "$tmp/zfrp"
"$tmp/zfrp" version || die "程序无法在本机运行"
mv -f "$tmp/zfrp" "$bin" # 同一文件系统内改名，不影响正在运行的旧程序

mkdir -p "$conf"
chmod 0700 "$conf"
{
  echo "ZFRP_PANEL_URL=$panel"
  if [ -n "$code" ]; then echo "ZFRP_ENROLL_CODE=$code"; fi
  if $insecure; then echo "ZFRP_ALLOW_INSECURE=true"; fi
} >"$conf/agent.env.new"
mv -f "$conf/agent.env.new" "$conf/agent.env"

cat >"$unit" <<'EOF'
[Unit]
Description=ZFrp agent
Wants=network-online.target
After=network-online.target

[Service]
EnvironmentFile=/etc/zfrp-agent/agent.env
ExecStart=/usr/local/bin/zfrp agent
StateDirectory=zfrp-agent
StateDirectoryMode=0700
Restart=always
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
  echo "安装完成。查看日志：journalctl -u zfrp-agent -f"
else
  echo "程序已安装到 $bin。未检测到 systemd，请自行以下列方式运行："
  echo "  set -a; . $conf/agent.env; set +a; $bin agent"
fi
