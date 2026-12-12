#!/usr/bin/env bash
# magcraw 一键部署（Linux + systemd）
#
#   sudo ./install.sh              # 用当前目录的 ./magcraw，没有就用 go build
#   sudo ./install.sh ./magcraw-linux-amd64
#   sudo PORT=9000 ./install.sh
#
# 首次安装从环境读取 CI_* 配置，升级保留 /etc/magcraw.env
set -euo pipefail

PREFIX="${PREFIX:-/opt/magcraw}"
PORT="${PORT:-8900}"
CONFIG=/etc/magcraw.env
ROOT=$(cd "$(dirname "$0")" && pwd)
SERVICE="/etc/systemd/system/magcraw.service"
BIN_SRC="${1:-}"

say() { printf '\033[36m==>\033[0m %s\n' "$*"; }
die() { printf '\033[31m[ERROR]\033[0m %s\n' "$*" >&2; exit 1; }

[[ $EUID -eq 0 ]] || die "请用 root 运行：sudo ./install.sh"
command -v systemctl >/dev/null || die "本机没有 systemd，请改用 ./start.sh 手动运行"

[[ "$PREFIX" =~ ^/[a-zA-Z0-9_./-]+$ ]] || die "PREFIX 需要不含空格的绝对路径"
if [[ ! "$PORT" =~ ^[1-9][0-9]{0,4}$ ]] || (( PORT > 65535 )); then
  die "PORT 应为 1–65535"
fi
if [[ -f "$SERVICE" ]] && ! grep -Fxq "ExecStart=$PREFIX/magcraw" "$SERVICE"; then
  die "现有服务的 ExecStart 与 $PREFIX/magcraw 不符，请核实 PREFIX"
fi

# 1. 确定二进制
if [[ -n "$BIN_SRC" ]]; then
  [[ -f "$BIN_SRC" ]] || die "找不到二进制：$BIN_SRC"
  BIN="$BIN_SRC"
elif [[ -f "$ROOT/magcraw" ]]; then
  BIN="$ROOT/magcraw"
else
  say "未找到 ./magcraw，尝试用 Go 现场构建"
  command -v go >/dev/null || die "缺少 Go，也不会自动下载；请先 go build -o magcraw . 或传入二进制路径"
  ( cd "$ROOT" && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o magcraw . )
  BIN="$ROOT/magcraw"
fi

# 密钥只写入 root 可读的 EnvironmentFile，不放在可公开读取的 unit 中。
if [[ ! -f "$CONFIG" ]]; then
  tmp=$(mktemp "$CONFIG.XXXXXX")
  trap 'rm -f "$tmp"' EXIT
  for name in CI_BASE CI_API_KEY CI_CORS_ORIGINS CI_RATE_LIMIT CI_PROXY CI_DELAY_MIN CI_DELAY_MAX; do
    value=${!name:-}
    [[ -n "$value" ]] || continue
    [[ "$value" != *$'\n'* && "$value" != *$'\r'* ]] || die "$name 含换行符"
    value=${value//\\/\\\\}
    value=${value//\"/\\\"}
    printf '%s="%s"\n' "$name" "$value" >> "$tmp"
  done
  chmod 0600 "$tmp"
  mv "$tmp" "$CONFIG"
  trap - EXIT
  if [[ -z "${CI_API_KEY:-}" && ! -f "$SERVICE" ]]; then
    say "未设置 CI_API_KEY，面板与 API 将允许匿名访问。请在对外开放前配置 $CONFIG"
  fi
else
  say "保留现有 $CONFIG，修改配置请编辑该文件"
fi

# 新装使用独立服务账号，升级时保留原 unit 的账号及数据归属。
service_user=magcraw
if [[ -f "$SERVICE" ]]; then
  service_user=$(sed -n 's/^User=//p' "$SERVICE" | tail -1)
  [[ -n "$service_user" ]] || die "请核实现有 unit 中的 User"
elif ! id -u "$service_user" >/dev/null 2>&1; then
  command -v useradd >/dev/null || die "创建服务账号需要 useradd"
  useradd --system --no-create-home --home-dir "$PREFIX" --shell /usr/sbin/nologin "$service_user"
fi

# 2. 安装目录（仅 data 可写）
say "安装到 $PREFIX"
install -d -m 0755 "$PREFIX"
if [[ ! "$BIN" -ef "$PREFIX/magcraw" ]]; then
  install -m 0755 "$BIN" "$PREFIX/magcraw.new"
  mv -f "$PREFIX/magcraw.new" "$PREFIX/magcraw"
fi
install -d -o "$service_user" -m 0750 "$PREFIX/data"

# 3. systemd unit
if [[ ! -f "$SERVICE" ]]; then
  say "写入 $SERVICE"
  cat > "$SERVICE" <<EOF
[Unit]
Description=magcraw magnet crawler panel
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$service_user
WorkingDirectory=$PREFIX
ExecStart=$PREFIX/magcraw
Restart=on-failure
RestartSec=3
Environment=PORT=$PORT
EnvironmentFile=$CONFIG
UMask=0077
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
ProtectHome=true
ReadWritePaths=$PREFIX/data

[Install]
WantedBy=multi-user.target
EOF

elif ! grep -Fxq "EnvironmentFile=$CONFIG" "$SERVICE"; then
  # 升级旧版 unit 时保留原先设置，用 drop-in 加载新配置。
  install -d -m 0755 "$SERVICE.d"
  printf '[Service]\nEnvironmentFile=%s\nUMask=0077\n' "$CONFIG" > "$SERVICE.d/20-magcraw-env.conf"
fi

systemctl daemon-reload
systemctl enable magcraw.service
systemctl restart magcraw.service
sleep 1
systemctl --no-pager --lines=5 status magcraw.service

say "部署完成，配置文件 $CONFIG"
say "查看日志：journalctl -u magcraw -f"
