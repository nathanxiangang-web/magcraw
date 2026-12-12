#!/usr/bin/env bash
# 不使用 systemd 时的后台启动（Linux/macOS）
set -euo pipefail

cd "$(dirname "$0")"
BIN="${BIN:-./magcraw}"
PORT="${PORT:-8900}"

[[ -x "$BIN" ]] || { echo "[ERROR] 找不到可执行文件 $BIN，先运行 go build -o magcraw ." >&2; exit 1; }
command -v curl >/dev/null || { echo "[ERROR] 启动检查需要 curl" >&2; exit 1; }
if [[ -f magcraw.pid ]]; then
  pid=$(cat magcraw.pid)
  if [[ "$pid" =~ ^[1-9][0-9]*$ ]] && kill -0 "$pid" 2>/dev/null; then
    echo "[ERROR] 已在运行（PID $pid），先执行 ./stop.sh" >&2
    exit 1
  fi
fi

umask 077
nohup env PORT="$PORT" "$BIN" >> magcraw.log 2>&1 &
pid=$!
echo "$pid" > magcraw.pid
for ((i=0; i<20; i++)); do
  sleep 0.5
  if ! kill -0 "$pid" 2>/dev/null; then
    rm -f magcraw.pid
    echo "[ERROR] 服务提前退出，请查看 magcraw.log" >&2
    exit 1
  fi
  if [[ $(curl --noproxy '*' -s --max-time 1 -o /dev/null -w '%{http_code}' "http://127.0.0.1:$PORT/healthz") == 204 ]]; then
    echo "已启动：http://127.0.0.1:$PORT  （PID $pid，日志 magcraw.log）"
    exit 0
  fi
done

echo "启动后未通过健康检查，请查看 magcraw.log" >&2
exit 1
