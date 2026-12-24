#!/usr/bin/env bash
# 模拟 jar 的冒烟测试：启动、探测健康接口、停止。
set -uo pipefail
cd "$(dirname "$0")"

PORT="${PORT:-18099}"
OUT="$(mktemp)"

APP_PORT="$PORT" APP_VERSION=smoke java -jar app.jar > "$OUT" 2>&1 &
PID=$!
sleep 3

echo "== health"
curl -s -w "  http=%{http_code}\n" "http://127.0.0.1:$PORT/actuator/health"
echo "== root"
curl -s -w "  http=%{http_code}\n" "http://127.0.0.1:$PORT/"
echo "== stdout"
cat "$OUT"

kill "$PID" 2>/dev/null
sleep 1
echo "== after stop (expect http=000)"
curl -s -o /dev/null -w "  http=%{http_code}\n" "http://127.0.0.1:$PORT/actuator/health"
rm -f "$OUT"
