#!/usr/bin/env bash
# 安装 Deploy/Ops Agent 为 systemd 服务。
#
# 用法（root / sudo）：
#   ./install.sh --roles deploy,ops \
#     --panel-url http://panel.example:8081 \
#     --enroll-token <一次性注册令牌> \
#     [--agent-url https://raw.../deploy-agent-linux-amd64] [--arch amd64|arm64] \
#     [--agent-sha256 <hex>] [--binary ./deploy-agent] [--config ./custom.yaml] \
#     [--whitelist-paths /opt/geelato/apps,/var/log] [--allowed-services nginx,my-svc]
#
# 说明：
#   - --roles 决定加载哪些职责：deploy（部署）、ops（运维），可同时启用
#   - 不传 --config 时脚本按参数生成 /etc/geelato/agent.yaml
#   - 启用 ops 时必须提供 --whitelist-paths（绝对路径，逗号分隔），否则生成默认 apps_root
#   - --agent-url 用于从 Git 仓库（或 HTTP 地址）下载 Agent 二进制；不传时使用 --binary 本地文件
set -euo pipefail

ROLES="deploy"
PANEL_URL=""
ENROLL_TOKEN=""
AGENT_URL=""
AGENT_SHA256=""
AGENT_ARCH=""
SRC_BIN="${SRC_BIN:-./deploy-agent}"
SRC_CFG=""
DATA_DIR="/var/lib/geelato-agent"
APPS_ROOT="/opt/geelato/apps"
SECRETS_DIR="/etc/geelato/secrets"
WHITELIST_PATHS=""
ALLOWED_SERVICES=""
SVC_USER="geelato"
INSTALL_DIR="/opt/geelato-agent"
CONFIG_DIR="/etc/geelato"
LOG_DIR="/var/log/geelato-agent"
SERVICE_NAME="geelato-agent"
TMP_DIR=""

cleanup() {
  if [ -n "${TMP_DIR:-}" ] && [ -d "$TMP_DIR" ]; then
    rm -rf "$TMP_DIR"
  fi
}
trap cleanup EXIT

while [ $# -gt 0 ]; do
  case "$1" in
    --roles) ROLES="$2"; shift 2 ;;
    --panel-url) PANEL_URL="$2"; shift 2 ;;
    --enroll-token) ENROLL_TOKEN="$2"; shift 2 ;;
    --agent-url) AGENT_URL="$2"; shift 2 ;;
    --agent-sha256) AGENT_SHA256="$2"; shift 2 ;;
    --arch) AGENT_ARCH="$2"; shift 2 ;;
    --binary) SRC_BIN="$2"; shift 2 ;;
    --config) SRC_CFG="$2"; shift 2 ;;
    --data-dir) DATA_DIR="$2"; shift 2 ;;
    --apps-root) APPS_ROOT="$2"; shift 2 ;;
    --secrets-dir) SECRETS_DIR="$2"; shift 2 ;;
    --whitelist-paths) WHITELIST_PATHS="$2"; shift 2 ;;
    --allowed-services) ALLOWED_SERVICES="$2"; shift 2 ;;
    --user) SVC_USER="$2"; shift 2 ;;
    --install-dir) INSTALL_DIR="$2"; shift 2 ;;
    --config-dir) CONFIG_DIR="$2"; shift 2 ;;
    --log-dir) LOG_DIR="$2"; shift 2 ;;
    -h|--help) sed -n '2,20p' "$0"; exit 0 ;;
    *) echo "未知参数: $1" >&2; exit 1 ;;
  esac
done

info() { echo "[INFO] $*"; }
warn() { echo "[WARN] $*"; }
fatal() { echo "[FATAL] $*" >&2; exit 1; }

[ "$(id -u)" -eq 0 ] || fatal "请用 root 或 sudo 运行"

if [ -n "$AGENT_ARCH" ]; then
  case "$(uname -m)" in
    x86_64|amd64) HOST_ARCH="amd64" ;;
    aarch64|arm64) HOST_ARCH="arm64" ;;
    *) fatal "不支持的 CPU 架构: $(uname -m)" ;;
  esac
  [ "$HOST_ARCH" = "$AGENT_ARCH" ] || fatal "脚本架构为 ${AGENT_ARCH}，本机架构为 ${HOST_ARCH}，请重新生成对应架构的安装命令"
fi

if [ -n "$AGENT_URL" ]; then
  info "下载 Agent: $AGENT_URL"
  TMP_DIR="$(mktemp -d)"
  SRC_BIN="${TMP_DIR}/deploy-agent"
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --retry 3 --connect-timeout 15 -o "$SRC_BIN" "$AGENT_URL" || fatal "下载 Agent 失败: $AGENT_URL"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$SRC_BIN" "$AGENT_URL" || fatal "下载 Agent 失败: $AGENT_URL"
  else
    fatal "需要 curl 或 wget 才能下载 Agent"
  fi
  if [ -n "$AGENT_SHA256" ]; then
    command -v sha256sum >/dev/null 2>&1 || fatal "缺少 sha256sum，无法校验 Agent"
    echo "${AGENT_SHA256}  ${SRC_BIN}" | sha256sum -c - >/dev/null 2>&1 || fatal "Agent 文件 sha256 校验失败"
  fi
fi
[ -f "$SRC_BIN" ] || fatal "找不到二进制 $SRC_BIN"

ROLES="$(echo "$ROLES" | tr -d ' ' | tr 'A-Z' 'a-z')"
case ",$ROLES," in
  *",deploy,"*|*",ops,"*) ;;
  *) fatal "roles 只能是 deploy、ops 或 deploy,ops" ;;
esac
if [ -n "$SRC_CFG" ] && [ ! -f "$SRC_CFG" ]; then
  fatal "找不到配置文件 $SRC_CFG"
fi
if [ -z "$SRC_CFG" ] && [ -z "$PANEL_URL" ]; then
  fatal "需要 --config 或 --panel-url"
fi

HAS_OPS=0
case ",$ROLES," in *",ops,"*) HAS_OPS=1 ;; esac
if [ "$HAS_OPS" -eq 1 ] && [ -z "$WHITELIST_PATHS" ]; then
  WHITELIST_PATHS="$APPS_ROOT"
  warn "启用 ops 但未指定 --whitelist-paths，默认只允许操作 $APPS_ROOT"
fi

# 1. 专用用户
if ! id -u "$SVC_USER" >/dev/null 2>&1; then
  info "创建用户 $SVC_USER"
  useradd -r -s /usr/sbin/nologin -d "$DATA_DIR" "$SVC_USER"
fi

# 2. 目录
info "创建目录"
mkdir -p "$INSTALL_DIR" "$CONFIG_DIR" "$LOG_DIR" "$DATA_DIR"
if [ "$HAS_OPS" -eq 1 ]; then
  IFS=',' read -ra WL_DIRS <<< "$WHITELIST_PATHS"
  for d in "${WL_DIRS[@]}"; do
    [ -n "$d" ] && mkdir -p "$d"
  done
fi
if printf ',%s,' "$ROLES" | grep -q ',deploy,'; then
  mkdir -p "$APPS_ROOT"
fi
mkdir -p "$SECRETS_DIR"
chown root:"$SVC_USER" "$CONFIG_DIR"
chmod 0750 "$CONFIG_DIR"

# 3. 安装二进制与配置
BIN="$INSTALL_DIR/deploy-agent"
info "安装二进制到 $BIN"
cp "$SRC_BIN" "$BIN"
chmod 0755 "$BIN"
CONFIG_FILE="$CONFIG_DIR/agent.yaml"
if [ -n "$SRC_CFG" ]; then
  cp "$SRC_CFG" "$CONFIG_FILE"
else
  info "生成配置 $CONFIG_FILE"
  ROLES_YAML="$(echo "$ROLES" | sed 's/,/, /g')"
  cat > "$CONFIG_FILE" <<EOF
panel:
  url: $PANEL_URL
  enrollment_token: $ENROLL_TOKEN

paths:
  data_dir: $DATA_DIR
  apps_root: $APPS_ROOT
  secrets_dir: $SECRETS_DIR

agent:
  roles: [$ROLES_YAML]

runtime:
  heartbeat_interval_sec: 15
  claim_hold_sec: 25
  lease_ttl_sec: 60
  lease_renew_sec: 30
  job_timeout_sec: 600
  java_bin: java

logging:
  level: info
  file: $LOG_DIR/agent.log
  max_size_mb: 50
  max_backups: 5
EOF
  if [ "$HAS_OPS" -eq 1 ]; then
    {
      echo ""
      echo "ops:"
      echo "  max_concurrent: 1"
      echo "  approval_timeout_sec: 600"
      echo "  poll_interval_sec: 2"
      echo "  safety:"
      echo "    dry_run_enabled: true"
      echo "    whitelist_paths:"
      IFS=',' read -ra WL_DIRS <<< "$WHITELIST_PATHS"
      for d in "${WL_DIRS[@]}"; do
        [ -n "$d" ] && echo "      - $d"
      done
      echo "    blocked_patterns: [\"rm -rf\", \"mkfs\", \"shutdown\"]"
      echo "    approval_risk_levels: [HIGH, CRITICAL]"
      if [ -n "$ALLOWED_SERVICES" ]; then
        echo "    allowed_services:"
        IFS=',' read -ra SVC_LIST <<< "$ALLOWED_SERVICES"
        for s in "${SVC_LIST[@]}"; do
          [ -n "$s" ] && echo "      - $s"
        done
      else
        echo "    allowed_services: []"
      fi
      echo "  llm:"
      echo "    router: auto"
      echo "    timeout_sec: 60"
      echo "    cloud:"
      echo "      provider: deepseek"
      echo "      api_key: \"\""
      echo "      base_url: https://api.deepseek.com"
      echo "      model: deepseek-chat"
      echo "    local:"
      echo "      base_url: http://127.0.0.1:11434"
      echo "      model: qwen2.5-coder:14b"
    } >> "$CONFIG_FILE"
  fi
fi
chmod 0640 "$CONFIG_FILE"
chown root:"$SVC_USER" "$CONFIG_FILE"

# 4. 权限
chown -R "$SVC_USER":"$SVC_USER" "$LOG_DIR" "$DATA_DIR" "$INSTALL_DIR"
if printf ',%s,' "$ROLES" | grep -q ',deploy,'; then
  chown -R "$SVC_USER":"$SVC_USER" "$APPS_ROOT"
fi

# 5. systemd 单元
info "注册 systemd 服务 $SERVICE_NAME"
cat > "/etc/systemd/system/${SERVICE_NAME}.service" <<EOF
[Unit]
Description=Geelato Deploy/Ops Agent
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
User=$SVC_USER
Group=$SVC_USER
WorkingDirectory=$INSTALL_DIR
ExecStart=$BIN serve --config $CONFIG_FILE
Restart=on-failure
RestartSec=10s
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
EOF

# 6. 启动
systemctl daemon-reload
systemctl enable "$SERVICE_NAME"
systemctl restart "$SERVICE_NAME"

info "安装完成"
echo ""
echo "职责:   $ROLES"
echo "状态:   systemctl status $SERVICE_NAME"
echo "日志:   tail -f $LOG_DIR/agent.log"
echo "配置:   $CONFIG_FILE"
if [ "$HAS_OPS" -eq 1 ]; then
  echo "提示:   仅在 Agent 本机配置 LLM 凭证（GEELATO_AGENT_CLOUD_KEY 或 ops.llm.cloud.api_key）"
  echo "        高危服务重启需先把服务名加入 ops.safety.allowed_services"
fi
