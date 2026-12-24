# Deploy / Ops Agent 使用说明

> 任务模型、字段校验、签名规则与 HTTP 协议的完整契约见 [task-spec.md](task-spec.md)。
>
> 执行结果与执行过程数据（事件、日志、审批、结果 JSON、查询端结构）的返回规范见 [task-result-spec.md](task-result-spec.md)。

> **白话导读**
>
> Agent 是装在每台目标服务器上的一个后台程序。它不开放任何端口，只是主动去问控制面板"有活吗"：有部署任务就换版本，有运维任务就按规则执行运维操作，然后回报结果。
>
> 一个 Agent 可以同时承担两种职责（角色），安装/配置时通过 `agent.roles` 选择：
>
> | 角色 | 做什么 |
> |---|---|
> | `deploy` | 部署应用：下载校验制品、解包、切换版本、重启、健康检查、失败自动回滚 |
> | `ops` | 运维任务：LLM 决策或显式指定工具，经安全校验/Dry-run/审批后执行，全程审计 |
>
> 两种角色共用一个进程、一个身份、一条心跳、一套任务库和审计库。

## 1. 能力与边界

- 只主动出站连接面板：注册一次、定时心跳（含指标与运行中任务）、长轮询领任务、续租、上报事件/日志/结果。
- 部署任务：Ed25519 验签 → 下载校验 → 解包 → 切换版本 → 重启 → 健康检查 → 清理旧版本；失败自动回滚。
- 运维任务：
  - 自然语言描述，由 LLM 选择工具与参数（云端 OpenAI 兼容接口 / 本地 Ollama 路由）；
  - 或显式指定工具与参数（跳过 LLM 决策，但仍走完整安全校验）；
  - 安全管线：工具/参数校验、路径白名单、关键字黑名单、风险等级判定、Dry-run、人工审批、审计落库。
- 任务带面板 Ed25519 签名，签名或有效期不对一律拒绝执行。
- 不做的事：不监听端口；recipe 与运维参数里都不能夹带 shell 命令；面板不持有机器登录凭证；LLM 凭证只保存在 Agent 本机。

## 2. 快速开始

需要 Go 1.22+ 和 JDK 11+。

```bash
go run ./cmd/deploy-agent demo
```

demo 会在本机启动 mock 面板（`127.0.0.1:18090`）和一个 `deploy,ops` 角色的 Agent，依次执行：

| 任务 | 类型 | 预期 |
|---|---|---|
| job-0001 | deploy 1.0.0 | 首次部署成功 |
| job-0002 | deploy 1.0.1 | 升级成功 |
| job-0003 | deploy 1.0.2 | 健康检查 503，失败并自动回滚到 1.0.1 |
| 运维任务 | ops tool: disk_usage_check | 检查 demo 工作目录占用并成功 |

结果查看：

```bash
curl http://127.0.0.1:18090/api/panel/v1/deployments
curl http://127.0.0.1:18090/api/panel/v1/deployments/job-0003
curl http://127.0.0.1:18090/api/panel/v1/nodes
curl http://127.0.0.1:18090/api/panel/v1/approvals
```

常用参数：`--workdir`、`--addr`、`--app-port`、`--exit-after`、`--keep-app`。

## 3. 命令

```
deploy-agent demo   [--workdir DIR] [--addr HOST:PORT] [--mock-jar FILE] [--app-port PORT] [--keep-app] [--exit-after DURATION]
deploy-agent serve  [--config FILE]              连接面板常驻运行
deploy-agent debug  --dir DIR [--config FILE]    调试模式：执行指定任务目录里的 job.json
deploy-agent jobs   [--config FILE | --data-dir DIR] list | show <job-id>
deploy-agent pack   --jar FILE --app NAME --version VER [--env KEY=VALUE ...] [--out DIR]
```

`serve` 与 `debug` 未显式传 `--config` 时都优先读取 `/etc/geelato/agent.yaml`，不存在时回退 `configs/deploy-agent.yaml`。

`jobs` 同时显示部署与运维任务记录，数据来自本地 SQLite（`deploy.db`）。

### 3.1 调试模式（debug）

```bash
deploy-agent debug --config examples/debug/agent-debug.yaml --dir examples/debug/java
```

- 读取指定目录下的 `job.json`，按 Agent 任务协议执行部署（`deploy`）、卸载（`uninstall`）或运维（`ops`）任务；
- **跳过签名、过期时间与角色（deploy/ops）限制**，但仍严格校验任务协议字段（未知字段/非法取值直接拒绝）；
- 不连接面板、不注册、不发心跳、不领任务、不续租、不上报结果；
- 不读写生产 `paths.data_dir` 下的 `deploy.db`、`audit.db`（ops 用临时审计库，结束后删除）、`identity.json`、`token`；
- 不修改 `/etc/geelato/agent.yaml`，只在指定任务目录写出 `agent.log`、`task.log`、`result.json`（每次执行覆盖）；
- 结果成功退出码 `0`，失败或协议错误退出码 `1`；`result.json` 与上报面板的 `CompleteResult` 结构一致；
- 正式任务协议要求 `artifact.download_url` 为完整 `http(s)://` URL（含 host，见 `docs/task-spec.md`）；调试模式例外，同时支持 `file://`、本地绝对路径以及相对任务目录的路径（禁止 `..` 越出任务目录）。
- 运维任务仍经过安全管线（路径白名单、工具校验、Dry-run、审计等）；调试模式无面板， approvals 不会自动通过；
- 完整示例见 [`examples/debug/README.md`](../examples/debug/README.md)：Java、Node.js、Docker、Go 四类任务。

任务目录规范：

```text
<dir>/
├── job.json         输入：任务协议（signature/exp 可为空；不会被修改）
├── artifact.tar.gz  可选输入：本地制品
├── agent.log        输出：Agent 自身处理日志
├── task.log         输出：任务执行日志（部署阶段事件/日志，或运维管线日志）
└── result.json      输出：执行结果（status/summary/error/rollback/started_at/finished_at）
```

## 4. 配置

加载顺序：内置默认值 → YAML → 环境变量覆盖。完整示例见 `configs/deploy-agent.yaml`。

### 4.1 基础与角色

| 配置项 | 默认值 | 说明 |
|---|---|---|
| `panel.url` | 必填 | 控制面板地址 |
| `panel.enrollment_token` | 空 | 首次注册一次性令牌；注册成功后可从配置删掉 |
| `paths.data_dir` | `/var/lib/geelato-agent` | 任务记录、日志、身份、审计库 |
| `paths.apps_root` | `/opt/geelato/apps` | 部署应用目录根 |
| `paths.secrets_dir` | `/etc/geelato/secrets` | 密钥文件目录 |
| `agent.roles` | `[deploy]` | 职责列表：`deploy`、`ops`，可同时配置 |
| `runtime.tags` | 空 | 注册上报标签 |
| `runtime.heartbeat_interval_sec` | `15` | 心跳间隔 |
| `runtime.claim_hold_sec` | `25` | 长轮询领任务时长 |
| `runtime.lease_ttl_sec` | `60` | 任务租约时长 |
| `runtime.lease_renew_sec` | `30` | 续租间隔（须小于租约） |
| `runtime.job_timeout_sec` | `600` | 单任务最长执行时间 |
| `runtime.java_bin` | `java` | `process` 部署策略使用 Java 运行时的可执行文件；Node.js 使用 PATH 中的 `node`，Go 直接执行制品里的入口二进制 |
| `logging.level` | `info` | `info` / `debug`（debug 输出 HTTP 请求、部署阶段耗时、命令、LLM/审批等详细调试日志） |
| `logging.file` | 空 | 日志文件路径；为空输出到 stdout。systemd/Windows 安装默认写入 `/var/log/geelato-agent/agent.log` / 安装目录 `logs/agent.log` |
| `logging.max_size_mb` | `50` | 单个日志文件最大 MB，超过后按 `.1`…`.N` 轮转 |
| `logging.max_backups` | `5` | 保留历史日志文件数量 |

环境变量：`GEELATO_DEPLOY_PANEL_URL`、`GEELATO_DEPLOY_ENROLL_TOKEN`、`GEELATO_DEPLOY_DATA_DIR`、`GEELATO_DEPLOY_APPS_ROOT`、`GEELATO_DEPLOY_SECRETS_DIR`、`GEELATO_AGENT_ROLES`、`GEELATO_AGENT_CLOUD_KEY`、`GEELATO_DEPLOY_LOG_LEVEL`、`GEELATO_DEPLOY_LOG_FILE`。

### 4.2 运维角色配置

| 配置项 | 默认值 | 说明 |
|---|---|---|
| `ops.max_concurrent` | `1` | 同时执行的运维任务数 |
| `ops.approval_timeout_sec` | `600` | 等待人工审批的最长时长 |
| `ops.poll_interval_sec` | `2` | 审批状态轮询间隔 |
| `ops.safety.dry_run_enabled` | `true` | 中高危/需审批任务先 Dry-run |
| `ops.safety.whitelist_paths` | 必填（启用 ops 时） | 运维工具允许操作的绝对路径前缀列表 |
| `ops.safety.blocked_patterns` | 内置若干 | 参数/推理出现这些关键字直接拒绝 |
| `ops.safety.approval_risk_levels` | `[HIGH, CRITICAL]` | 需要人工审批的风险等级 |
| `ops.safety.allowed_services` | 空 | `service_restart` 允许操作的服务名白名单，空=禁止重启 |
| `ops.llm.router` | `auto` | `auto`（敏感任务走本地）/ `cloud` / `local` |
| `ops.llm.timeout_sec` | `60` | LLM 调用超时 |
| `ops.llm.cloud.*` | - | OpenAI 兼容接口：`provider`、`api_key`、`base_url`、`model` |
| `ops.llm.local.*` | - | Ollama：`base_url`、`model` |

启用 `ops` 角色但未配置 `ops.safety.whitelist_paths` 时，Agent 拒绝启动（避免沿用过宽的空白名单）。

LLM 凭证只放 Agent 本机配置或环境变量 `GEELATO_AGENT_CLOUD_KEY`，不经过面板。

## 5. 安装

### Linux（systemd）

```bash
sudo ./deploy/systemd/install.sh \
  --roles deploy,ops \
  --panel-url http://panel.example:8081 \
  --enroll-token <token> \
  --whitelist-paths /opt/geelato/apps,/var/log \
  --binary ./deploy-agent
```

- 不传 `--config` 时按参数生成 `/etc/geelato/agent.yaml`（目录 `root:geelato 0750`，文件 `root:geelato 0640`）；也可 `--config custom.yaml` 直接使用现成配置（会被复制到 `/etc/geelato/agent.yaml`）。
- systemd 服务以 `deploy-agent serve --config /etc/geelato/agent.yaml` 启动；手工执行 `deploy-agent serve` 时也会优先读取 `/etc/geelato/agent.yaml`（不存在时回退 `configs/deploy-agent.yaml`）。
- 只装 `deploy` 时无需 `--whitelist-paths`；脚本按角色只创建需要的目录。
- 安装需要 root；运行用户默认为 `geelato`，可通过 `--user` 覆盖。

### Windows

```powershell
.\deploy\windows\install.ps1 -Roles "deploy,ops" `
  -PanelUrl "http://panel.example:8081" -EnrollToken "<token>" `
  -BinaryPath .\deploy-agent.exe -WhitelistPaths "C:\GeelatoAgent\apps,C:\logs"
```

同样支持 `-ConfigPath` 直接使用已有配置；脚本注册名为 `GeelatoAgent`（可用 `-ServiceName` 修改）的 Windows 服务。

### 角色变更

已注册机器的身份存在 `paths.data_dir`；修改配置的 `agent.roles` 并重启即可切换职责，心跳会把新角色上报给面板，不需要重新注册。

## 6. 部署任务

制品是 `tar.gz`，文件名 `<app>@<version>.tar.gz`。仅接受普通文件与目录，拒绝路径穿越与链接条目。

recipe 是严格 JSON，只允许白名单字段（`executor`、`host`、`docker`、`env`、`healthcheck`、`env_files`、`precheck`、`retain_releases`），规则与默认值与原版一致：

- `host.strategy`: `process` 或 `systemd`；`docker` 需 `docker.compose_file`。
- `env`: 可选 `map[string]string`，任务声明的**非密钥**环境变量（随任务签名）：
  - 仅 `host.strategy=process` 或 `executor=docker` 允许；`systemd` 需在 unit 中配置环境；
  - key 规则 `^[A-Za-z_][A-Za-z0-9_]{0,127}$`，value 为字符串且 <= 4096 字节、不含 NUL，最多 128 项；
  - 会出现在任务 payload / `job.json` 中，不能放密钥；密钥继续用 `env_files`；
  - process：启动应用时注入，优先级 `run.env` < `recipe.env` < `env_files`（后者覆盖同名 key），`JVM_OPTS` 同样生效；
  - docker：注入 `docker compose` 子进程环境，用于 Compose 文件中的 `${KEY}` 插值；容器内环境仍需 Compose `environment`/`env_file` 声明。
- `host.strategy=process` 支持三种运行方式（`host.runtime`）：

  | `host.runtime` | 入口字段 | 启动命令 | 说明 |
  |---|---|---|---|
  | 空或 `java`（默认） | `host.jar`，默认 `app.jar` | `java $JVM_OPTS -jar current/<jar>` | 旧任务完全兼容；`host.entry` 不允许 |
  | `node` | `host.entry`（如 `server.js`） | `node current/<entry>` | 需要 PATH 中有 `node`；`host.jar` 必须为空 |
  | `go` | `host.entry`（如 `app`） | `current/<entry>` | 直接执行制品中的可执行文件；需要打包时保留 `0755` 权限；无外部运行时 |

  `runtime=node/go` 时 `unpack` 阶段会校验制品内是否存在 `host.entry` 指定的入口文件；
  `runtime=java` 时校验 `host.jar`。`host.entry` 为普通文件名（不含路径分隔符）。
- `healthcheck`: `http` / `tcp` / `systemd`；默认路径 `/actuator/health`、间隔 5s、重试 12 次。
- `env_files`: 只能引用 `paths.secrets_dir` 下的文件，仅 process 策略注入应用进程，取值不会出现在上报日志；与 `run.env`、`recipe.env` 同名时覆盖前者。
- `precheck.min_free_disk_mb` 默认 1024；`retain_releases` 默认 5。

阶段：`precheck → download → unpack → switch → reload → healthcheck → cleanup`；`switch` 之后失败触发回滚（`rollback`）。应用目录：`<apps_root>/<app>/` 下 `incoming/`、`releases/<version>/`、`current`、`shared/{logs,run}`；进程输出写入 `shared/logs/app.out`。
Java / Node.js / Docker / Go 的完整调试示例与 `job.json` 见 `examples/debug/`（详见该目录 README）。

## 7. 运维任务

### 7.1 两种输入

```json
{"mode":"llm","description":"查看 /var/log/nginx 的磁盘占用"}
```

```json
{"mode":"tool","tool":"disk_usage_check","params":{"path":"/var/log/nginx","top":20}}
```

- `llm` 模式要求 `ops.llm` 至少配置云端或本地模型之一；未配置时任务失败并给出明确错误。
- `tool` 模式不调用 LLM，但同样经过参数黑名单、工具存在性、路径白名单、风险等级、Dry-run、审批与审计。
- 可选 `timeout_sec`（覆盖单个任务超时）、`model_routing_hint`。

### 7.2 内置工具

| 工具 | 风险 | 说明 |
|---|---|---|
| `disk_usage_check` | LOW | 统计目录占用与 TOP N 大文件（只读） |
| `clean_logs` | MEDIUM | 删除匹配模式下超过 N 天的日志（支持 `dry_run`） |
| `backup_database` | MEDIUM | mysqldump / pg_dump 备份并滚动清理（支持 `dry_run`） |
| `service_restart` | HIGH | restart/stop/start 服务；服务名必须在 `ops.safety.allowed_services`；需审批 |

所有路径参数必须命中 `ops.safety.whitelist_paths`；`service_restart` 只允许白名单服务。

### 7.3 阶段与审批

运维任务阶段：`validate → dryrun（中高危）→ approval（高危，若触发）→ execute`。

高危任务流程：

1. 执行 Dry-run（工具在 `dry_run=true` 时只返回预览，不产生副作用）。
2. `POST /api/agent/v1/jobs/{id}/approvals` 提交审批（含工具、参数、风险等级、Dry-run 结果、影响路径、`plan_hash`）。
3. 按 `ops.poll_interval_sec` 轮询 `GET /api/agent/v1/jobs/{id}/approvals/{approvalId}`；等待期间租约照常续期。
4. 面板通过 `POST /api/panel/v1/approvals/{id}/approve|reject` 决定；拒绝/超时任务失败且不执行。
5. 相同任务 + 相同 `plan_hash` 重派时复用已有审批，不重复打扰审批人。

审计：LLM 调用、参数校验、Dry-run、审批、工具执行写入 `paths.data_dir/audit.db`，阶段事件按任务类型写入 `deploy` 或 `ops` 阶段。

## 8. 与面板的协议

Agent 请求都带 `Authorization: Bearer <token>`（注册除外）。

| 端点 | 用途 |
|---|---|
| `POST /api/agent/v1/register` | 一次性令牌换取 Agent ID、永久令牌、面板公钥；上报 `roles`、`tags` |
| `POST /api/agent/v1/heartbeat` | 上报指标、运行中任务 ID 列表与当前 `roles` |
| `POST /api/agent/v1/jobs/claim?wait=25` | 长轮询领任务；面板按节点定向与角色过滤（`deploy` / `uninstall` / `ops`，卸载沿用 deploy 角色） |
| `POST /api/agent/v1/jobs/{id}/lease` | 续租 |
| `POST /api/agent/v1/jobs/{id}/events` | 上报阶段事件 |
| `POST /api/agent/v1/jobs/{id}/logs` | 上报日志（单任务保留最近 2000 行） |
| `POST /api/agent/v1/jobs/{id}/complete` | 上报终态 |
| `GET /api/agent/v1/artifacts/{id}/download` | 下载部署制品 |
| `POST /api/agent/v1/jobs/{id}/approvals` | 提交运维高危审批请求 |
| `GET /api/agent/v1/jobs/{id}/approvals/{approvalId}` | 查询审批状态 |

任务签名覆盖任务除 `signature` 外的全部字段：部署任务按原有字段顺序，卸载任务同布局但 `version` / `artifact` 为空、recipe 只带停止方式（校验不补默认值，canonical 与面板发的原样一致），运维任务把 `ops` 的 JSON 摘要计入签名。

任务类型与阶段：

| type | 阶段 | 说明 |
|---|---|---|
| `deploy` | `precheck → download → unpack → switch → reload → healthcheck → cleanup`（失败走 `rollback`） | 部署/更新：下载制品、按版本目录切换 current、健康检查不过自动回退 |
| `uninstall` | `precheck → stop → remove` | 卸载：按 recipe 停止方式停应用后删除整个 `apps/<app>` 目录；幂等，目录不存在也算成功；无回滚语义 |
| `ops` | `validate → dryrun → approval → execute` | 运维任务（§7） |

面板侧接口：

| 端点 | 用途 |
|---|---|
| `GET/POST/PUT/DELETE /api/panel/v1/tasks` 等 | 发布任务 CRUD（op = deploy/update/uninstall，带分组/标签/环境/目标节点） |
| `POST /api/panel/v1/tasks/{id}/run` | 执行一次任务（body 可带 `version`，默认该应用最新制品） |
| `GET /api/panel/v1/executions/{id}` 等 | 执行详情（各节点任务与阶段时间线）、日志、`POST .../rollback` 按历史版本回滚 |
| `GET /api/panel/v1/artifacts` | 制品目录扫描（供执行时选版本） |
| `GET/POST /api/panel/v1/deployments` 等 | 直发部署任务（不经发布任务，等价旧接口） |
| `GET /api/panel/v1/jobs`、`GET /api/panel/v1/jobs/{id}` | 通用任务列表/详情 |
| `POST /api/panel/v1/ops-tasks` | 创建运维任务 |
| `GET /api/panel/v1/nodes` | 节点列表（含角色与指标） |
| `GET /api/panel/v1/approvals` | 审批列表 |
| `POST /api/panel/v1/approvals/{id}/approve\|reject` | 同意/拒绝审批 |

## 9. 查看任务结果

### 9.1 本地任务执行目录

每次 Agent 收到并处理一个任务，都会在 `paths.data_dir/jobs/` 下生成一个独立的随机目录（例如 `jobs/20261224-160102-a1b2c3d4/`，同一任务重派也会生成新目录）：

```
<jobs_dir>/
├── job.json       # 从面板收到的任务协议原文（含签名；重放无原文时按解码结构序列化）
├── agent.log      # Agent 自身处理该任务的日志（领取、验签/拒绝、重放、开始/结束、续租、上报结果等）
├── task.log       # 任务执行日志（部署阶段事件与日志 / 运维管线事件与日志，保留密钥脱敏）
└── result.json    # 最终执行结果（与上报面板的 CompleteResult 一致，原子写入）
```

- 目录权限 `0700`，文件权限 `0600`。
- 验签失败、角色不匹配、本地重放、失败回滚等场景同样生成目录与 `result.json`。
- `result.json` 内容字段：`status`、`summary`、`error`、`rollback`、`started_at`、`finished_at`。
- 任务归档写入失败只记录告警，不影响任务执行与面板上报。

### 9.2 面板与本机查询

面板侧接口如上。本机：

```bash
deploy-agent jobs --config /etc/geelato/agent.yaml list
deploy-agent jobs --config /etc/geelato/agent.yaml show job-0003
```

## 10. 平台差异与部署策略前提

- Windows：无软链权限时 `current` 用 junction 实现，切换不是原子的；停应用用 `taskkill /F`；不保留可执行位；没有 systemd；docker 策略需本机有 Docker。
- systemd 与 docker 策略的宿主前提（unit 模板、sudoers 放行 `systemctl`、Agent 用户可执行 `docker`）与原文档一致，上线前需在测试机验证。
- 运维 `service_restart` 在 Linux 上执行 `systemctl <action> <service>`，Windows 上执行 `sc.exe <action> <service>`，需以具备对应权限的用户运行 Agent，并配置 `allowed_services`。

## 11. 开发与验证

```bash
make deploy-agent          # 构建当前平台
make deploy-agent-linux    # 交叉编译 Linux amd64 + arm64
make deploy-agent-windows  # 交叉编译 Windows amd64
make test-deploy           # 单元测试
make vet-deploy            # 静态检查
```

`go test -short ./...` 可跳过需要真实 java 进程的用例。
