#!/usr/bin/env bash
# 停止 ./start.sh 启动的进程；systemd 安装的请用 systemctl stop magcraw
set -euo pipefail
cd "$(dirname "$0")"
PIDFILE=magcraw.pid
BIN="${BIN:-./magcraw}"

if [[ ! -f "$PIDFILE" ]]; then
  echo "没有 $PIDFILE，可能不是 ./start.sh 启动的。"
  if command -v systemctl >/dev/null && systemctl is-active --quiet magcraw 2>/dev/null; then
    echo "检测到 systemd 服务在运行，请用：sudo systemctl stop magcraw"
  fi
  exit 0
fi

pid="$(cat "$PIDFILE")"
if [[ ! "$pid" =~ ^[1-9][0-9]*$ || "$pid" == 1 ]]; then
  echo "[ERROR] $PIDFILE 内容无效，已取消停止操作" >&2
  exit 1
fi
if kill -0 "$pid" 2>/dev/null; then
  if [[ -d /proc/$pid && ! /proc/$pid/exe -ef "$BIN" ]]; then
    echo "[ERROR] PID $pid 与 $BIN 不匹配，请核对进程和 PID 文件" >&2
    exit 1
  fi
  kill -TERM "$pid"
  for ((i=0; i<14; i++)); do
    sleep 0.5
    if ! kill -0 "$pid" 2>/dev/null || [[ $(ps -p "$pid" -o stat=) == Z* ]]; then
      echo "已停止 PID $pid"
      rm -f "$PIDFILE"
      exit 0
    fi
  done
  echo "[ERROR] PID $pid 尚未停止，请查看 magcraw.log" >&2
  exit 1
fi
echo "PID $pid 已不在运行"
rm -f "$PIDFILE"
