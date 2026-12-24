# Agent 任务规范（Task Specification）

版本：v1（2026-12-24）

本文档定义 Geelato Deploy / Ops Agent 与控制面板之间的任务模型、字段校验、签名规则、执行流程、上报协议与安全约束，是 Agent 实现与面板实现的共同契约。

> 任务执行结果（`CompleteRequest`）与执行过程数据（阶段事件、日志、审批）的字段、返回格式、时序与查询端结构见 [task-result-spec.md](task-result-spec.md)。

---

## 1. 角色与范围

Agent 通过配置 `agent.roles` 声明职责，角色同时参与任务路由与执行准入：

| 角色 | 任务类型 `type` | 说明 |
|---|---|---|
| `deploy` | `deploy` | 部署应用：下载校验制品、解包、切换版本、重启、健康检查、失败回滚 |
| `ops` | `ops` | 运维任务：LLM 决策或显式工具调用，经安全管线后执行工具 |

规则：

- 默认角色为 `[deploy]`；可同时启用 `deploy,ops`。
- 角色随注册与每次心跳上报，面板按节点角色过滤任务。
- Agent 对验签通过但类型不在自身角色内的任务一律拒绝，回报失败：
  `rejected: job type "<type>" is not allowed for agent roles [<roles>]`。
- 未启用的角色不初始化对应模块：`deploy` 不加载 LLM/运维工具；`ops` 不读写部署应用目录。

---

## 2. 通用任务信封（Job Envelope）

面板下发给 Agent 的任务统一为 JSON 对象，字段如下：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `id` | string | 是 | 任务 ID，需满足名称规则（见 2.1） |
| `attempt` | int | 是 | 本次派发序号，从 1 开始；租约过期重派时递增 |
| `type` | string | 是 | `deploy` 或 `ops` |
| `agent_id` | string | 是 | 目标 Agent ID（非空） |
| `exp` | int64 | 是 | 任务签名过期时间（Unix 秒） |
| `signature` | string | 是 | 面板 Ed25519 签名（Base64，见第 3 节） |
| `app` / `version` / `artifact` / `recipe` | - | deploy 必填 | 仅 `type=deploy` 使用 |
| `ops` | object | ops 必填 | 仅 `type=ops` 使用，见 5.1 |

约束：

- Agent 使用严格 JSON 解码（未知字段直接拒绝）。
- `deploy` 任务不得携带 `ops`；`ops` 任务不得携带 `app`、`version`、`artifact.id`、`recipe.executor` 等部署字段。
- 名称字段（`id`、`app`、`version`、`ops.tool` 等）规则：`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`。
- 校验通过后，Agent 才进入验签与执行流程；校验/验签失败的任务不会被实际执行。

### 2.1 通用错误与拒绝

验签或有效性失败时，Agent 记录本地任务终态并上报：

| 失败情形 | 上报终态 |
|---|---|
| 未知字段 / 字段非法 | 解码失败，不执行（面板/客户端侧视为非法请求） |
| 签名过期 | `failed`，`error = "rejected: job signature expired"` |
| 签名不匹配 | `failed`，`error = "rejected: job signature invalid"` |
| 角色不匹配 | `failed`，`error = "rejected: job type ... is not allowed ..."` |

被拒绝任务的 `started_at` 与 `finished_at` 均为当前毫秒时间戳。

---

## 3. 签名规范

- 算法：Ed25519。
- 面板注册时通过 `panel_public_key`（32 字节原始公钥的 hex）下发给 Agent；Agent 使用该公钥验签。
- `signature = base64(Ed25519Sign(panel_private_key, SigningPayload))`。
- Agent 先检查 `exp`（Unix 秒）是否早于当前时间，再用公钥验签；任一步失败均拒绝执行。

### 3.1 deploy 任务签名内容

字段按下列顺序以 `|` 连接：

```
id | attempt | type | app | version | agent_id |
artifact.id | artifact.sha256 | artifact.size(十进制) | artifact.download_url |
sha256_hex(json_marshal(recipe)) | exp
```

其中 `recipe` 为**补全默认值后**的结构，序列化规则与 Go `encoding/json` 对 `api.Recipe` 的结果一致：

- 字段按结构体顺序输出，无 `omitempty`；
- `recipe` 字段顺序：`executor`、`host`、`docker`、`env`（非空时输出）、`healthcheck`、`env_files`、`precheck`、`retain_releases`；
- `host`：`strategy`、`unit`、`jar` 始终输出；`runtime`（`java` | `node` | `go`）与 `entry` 仅在非空时输出（`omitempty`，旧 Java recipe 不出现这两个字段，签名保持不变）；
- `docker`：`compose_file`；
- `env`：`map[string]string`，未提供或为空对象时省略；非空时按 key 字典序递归输出（与 Go `encoding/json` 对 map 的序列化一致），值必须是字符串；
- `healthcheck`：`type`、`port`、`path`、`interval_sec`、`retries`；
- `precheck`：`min_free_disk_mb`；
- `env_files` 未提供时为 `null`，提供空数组时为 `[]`；
- 字符串按 Go `encoding/json` 默认规则转义（含 `<`、`>`、`&` 转为 `\u003c` 等）。

### 3.2 ops 任务签名内容

字段按下列顺序以 `|` 连接：

```
id | attempt | type | agent_id | sha256_hex(json_marshal(ops)) | exp
```

`ops` 的 JSON 序列化与 Go `encoding/json` 对 `api.OpsTask` 的结果一致：

- 字段顺序：`mode`、`description`、`tool`、`params`、`timeout_sec`、`model_routing_hint`；
- `description`、`tool`、`params`、`timeout_sec`、`model_routing_hint` 为空/零值时省略；
- `params` 为 map，键按字典序递归排序；
- 字符串使用 Go 默认 JSON 转义规则。

### 3.3 签名覆盖范围

签名覆盖任务除 `signature` 外的全部有效内容（deploy 通过 recipe 摘要覆盖整个 recipe，ops 通过 ops 摘要覆盖整个 ops）；任务任何字段被篡改都会导致验签失败。

---

## 4. Deploy 任务规范

### 4.1 任务结构

```json
{
  "id": "job-0001",
  "attempt": 1,
  "type": "deploy",
  "agent_id": "agent_1",
  "app": "order-service",
  "version": "1.0.0",
  "artifact": {
    "id": "order-service@1.0.0",
    "sha256": "<64 位小写 hex>",
    "size": 12345,
    "download_url": "https://panel.example:8081/api/agent/v1/artifacts/order-service@1.0.0/download"
  },
  "recipe": {
    "executor": "host",
    "host": {"strategy": "process", "jar": "app.jar"},
    "env": {"APP_ENV": "prod", "FEATURE_FLAG": "on"},
    "healthcheck": {"type": "http", "port": 8080, "path": "/actuator/health", "interval_sec": 5, "retries": 12},
    "env_files": [],
    "precheck": {"min_free_disk_mb": 1024},
    "retain_releases": 5
  },
  "exp": 1799999999,
  "signature": "<base64>"
}
```

校验规则：

- `app`、`version`、`artifact.id`、`artifact.download_url` 非空；`artifact.sha256` 为 64 位小写 hex；`artifact.size >= 0`。
- `artifact.download_url` 必须是**完整的 `http://` 或 `https://` URL**（包含协议与 host，例如 `https://panel.example:8081/api/agent/v1/artifacts/app@1.0.0/download`）；相对路径、`file://`、`ftp://` 或其他无 host 的值一律拒绝。Agent 直接请求该 URL，不再自行拼接面板 base URL。
  - 例外：本地 `debug` 调试模式单独允许本地路径 / `file://` / 相对任务目录的路径，见 `docs/deploy-agent.md` 调试模式说明。
- `recipe` 严格白名单字段：`executor`、`host`、`docker`、`env`、`healthcheck`、`env_files`、`precheck`、`retain_releases`，出现其他字段直接拒绝。
- `env` 为任务携带的**非密钥**环境变量（`map[string]string`，可省略）：
  - 仅允许 `executor=host` 且 `host.strategy=process`，或 `executor=docker`；`systemd` 等其他组合禁止；
  - key 必须匹配 `^[A-Za-z_][A-Za-z0-9_]{0,127}$`；value 必须是字符串、长度不超过 4096 字节、不能包含 NUL；最多 128 项；
  - `recipe.env` 会出现在签名任务、面板任务 payload、任务目录 `job.json` 和日志上下文中，**不能存放密钥**；密钥请使用 `env_files`；
  - process 策略：在 `reload` 启动应用时注入应用进程环境，优先级为 **制品 `run.env` < `recipe.env` < `env_files`**（后者覆盖同名 key）；`JVM_OPTS` 等变量同样生效；只影响应用进程，不修改 Agent 或宿主机的全局环境；
  - Docker 策略：传入 `docker compose` 子进程环境，用于 Compose 文件中的 `${KEY}` 插值；容器内环境变量仍需 Compose 的 `environment` / `env_file` 引用 `${KEY}` 或使用制品内 `run.env`。`recipe.env` 不会自动注入容器内部，`env_files` 也不会注入 Docker CLI 或容器；
  - 未提供或空对象不参与签名序列化，旧 Java 任务签名保持兼容。
- `executor=host`：
  - `host.strategy` 只能为 `process` 或 `systemd`；
  - `systemd` 时 `host.unit` 必须匹配 `^geelato-app@[a-z0-9][a-z0-9._-]{0,63}$`，且禁止 `host.runtime` / `host.entry` / `recipe.env`；
  - `process` 时 `host.runtime` 可选：空或 `java`（默认）、`node`、`go`；其他值拒绝；
  - `java`（含未写 `runtime`）：`host.jar` 默认 `app.jar`，且为不带路径分隔符的普通文件名；`host.entry` 必须为空；
  - `node` / `go`：`host.entry` 必填且为普通文件名（`node` 如 `server.js`，`go` 为可执行文件名如 `app`）；`host.jar` 必须为空；
  - `env_files` 中的密钥与 JVM/Node/Go 进程环境均会注入；`java` 使用 `JVM_OPTS`，`node`/`go` 可通过 `run.env` / `recipe.env` / `env_files` 配置运行时环境变量。
- `executor=docker`：`docker.compose_file` 必填且为普通文件名（不能含 `/`、`\`、`:`，不能是 `.`/`..`）；可配置 `recipe.env` 用于 Compose `${KEY}` 插值。
- `healthcheck.type` 为 `http`、`tcp` 或 `systemd`：
  - `http`/`tcp`：`port` 1–65535；`http.path` 默认 `/actuator/health` 且必须以 `/` 开头；
  - `systemd`：要求 `host.unit` 非空。
- `healthcheck.interval_sec` 默认 5，范围 1–60；`retries` 默认 12，范围 1–120。
- `env_files` 每项必须是绝对路径且不含 `..`；实际执行时还要求位于 `paths.secrets_dir` 之下。
- `env` 为非密钥运行时变量，使用 `run.env` / `recipe.env` / `env_files` 的优先级合并；密钥不得写入 `recipe.env`，只能放 `env_files` 指向的受限文件。
- `precheck.min_free_disk_mb` 默认 1024，`>= 0`；`retain_releases` 默认 5，范围 1–50。

### 4.2 执行阶段

按固定顺序执行，每阶段上报 `started` 与 `succeeded`/`failed` 事件：

```
precheck → download → unpack → switch → reload → healthcheck → cleanup
```

任一步失败后在条件满足时进入 `rollback`：

| 阶段 | 动作 | 失败影响 |
|---|---|---|
| `precheck` | 检查磁盘剩余空间、`env_files` 是否存在；process 策略按 `host.runtime` 检查 `java` / `node` 可用（`go` 无外部运行时要求）；`recipe.env` 在解码任务时已完成协议校验 | 无副作用 |
| `download` | 流式写入 `incoming/<job-id>.part` 并计算 sha256、校验大小与摘要 | 无副作用 |
| `unpack` | 解压到临时目录再改名到 `releases/<version>`，写入 `.artifact-sha256` 标记；拒绝路径穿越/链接条目；按运行方式校验 `host.jar`（java）或 `host.entry`（node/go）存在 | 无副作用 |
| `switch` | 记录原 `current` 指向（回滚锚点），再切换 `current` 到新版本 | 无副作用 |
| `reload` | 按策略重启：process 自管进程（`java -jar current/<jar>` / `node current/<entry>` / 直接执行 `current/<entry>`，注入合并后的 `run.env` + `recipe.env` + `env_files` 环境） / systemd / docker compose（`recipe.env` 传给 compose CLI 做 `${KEY}` 插值） | 触发回滚 |
| `healthcheck` | 按配置间隔重试探测，直到健康或次数用尽 | 触发回滚 |
| `cleanup` | 清理旧版本与临时文件，保留 `current` 指向版本与本次版本 | 不影响部署结果 |
| `rollback` | 把 `current` 切回锚点版本并重启、健康检查；首次部署无锚点时只停止应用并报 `no previous version to roll back to` | - |

任务最终上报：

- 成功：`status=succeeded`，`summary="<app> <version> deployed, healthcheck passed"`。
- 失败：`status=failed`，`error="<stage>: <message>"`；若有回滚结果则带 `rollback` 字段：

```json
{"performed": true, "version": "1.0.0", "healthy": true}
```

超时：默认 `runtime.job_timeout_sec`（600s），超时按当前阶段失败处理并触发回滚。

### 4.3 应用目录

```
<paths.apps_root>/<app>/
├── incoming/          下载中的临时文件
├── releases/
│   └── <version>/     解好的版本，含 .artifact-sha256
├── current            指向 releases/<version> 的链接（Windows 无软链权限时为 junction）
└── shared/
    ├── logs/          应用输出
    └── run/           进程号文件
```

---

## 4.4 Docker 部署任务（`executor=docker`）

Docker 部署同样属于 `deploy` 角色的 `type=deploy` 任务，通过 `recipe.executor="docker"` 选择容器执行器，不需要额外的角色。

### 4.4.1 任务示例

```json
{
  "id": "job-0020",
  "attempt": 1,
  "type": "deploy",
  "agent_id": "agent_1",
  "app": "order-service",
  "version": "2.1.0",
  "artifact": {
    "id": "order-service@2.1.0",
    "sha256": "<64 位小写 hex>",
    "size": 4567,
    "download_url": "https://panel.example:8081/api/agent/v1/artifacts/order-service@2.1.0/download"
  },
  "recipe": {
    "executor": "docker",
    "docker": {"compose_file": "compose.yaml"},
    "healthcheck": {"type": "tcp", "port": 8080, "interval_sec": 5, "retries": 12},
    "precheck": {"min_free_disk_mb": 1024},
    "retain_releases": 5
  },
  "exp": 1799999999,
  "signature": "<base64>"
}
```

### 4.4.2 recipe 校验规则

- `executor` 必须为 `"docker"`；此策略下忽略 `host` 字段（`host.strategy`、`host.unit` 不需填写）。
- `docker.compose_file` 必填，必须是普通文件名（不能含 `/`、`\`、`:`，不能是 `.`/`..`，需满足名称规则）。
- `healthcheck.type` 使用 `http` 或 `tcp`（容器健康检查应为已发布到宿主机的端口）：
  - `systemd` 类型要求 `host.unit` 非空，Docker 策略不应使用该类型；
  - `http`/`tcp` 端口规则同 4.1（1–65535），`http.path` 默认 `/actuator/health`。
- `env_files`、`precheck.min_free_disk_mb`、`retain_releases` 校验规则同 4.1。

### 4.4.3 制品内容

制品仍为 `<app>@<version>.tar.gz`，但 `unpack` 阶段只强制要求 `docker.compose_file` 指定的文件存在于制品根目录，不要求 `app.jar` 或 `run.env`。

建议制品包含：

| 文件 | 说明 |
|---|---|
| `compose.yaml` | 与 `docker.compose_file` 同名的 Compose 文件；镜像建议使用 digest 锁定（如 `image: repo/order-service@sha256:...`） |
| `run.env` | 可选，Compose 可通过 `env_file: run.env` 引用；相对路径基于 `current/`（即解包后的版本目录）解析 |
| 其他需要挂载/引用的文件 | Compose 中可使用相对路径引用，随版本一起发布 |

说明：`recipe.env` 会作为 `docker compose` 子进程环境变量传入，用于 Compose 文件中的 `${KEY}` 插值（例如 `environment: ["APP_ENV=${APP_ENV}"]`），不会自动注入容器内部；未在 Compose 中引用时不会生效。`recipe.env_files` 在 `precheck` 阶段会检查文件存在且位于 `paths.secrets_dir` 内，但 Docker 执行器不会自动把这些文件注入容器；容器环境变量应通过 Compose 的 `env_file`/`environment` 与 `current/run.env` 组合配置，密钥文件如需使用应由 Compose 以只读挂载方式引用（前提是 Agent 运行用户具备读取权限）。

### 4.4.4 执行阶段与 Docker 行为差异

阶段顺序不变：`precheck → download → unpack → switch → reload → healthcheck → cleanup`（失败回滚 `rollback`）。

| 阶段 | 通用行为 | Docker 策略差异 |
|---|---|---|
| `precheck` | 磁盘余量、`env_files`、按策略检查依赖 | 不检查 java；不主动探测 docker daemon/CLI，Docker 不可用时会在 `reload` 失败并触发回滚 |
| `download` | 下载并校验 sha256/size | 相同 |
| `unpack` | 解压到临时目录再切换到 `releases/<version>`，写 `.artifact-sha256` | 只要求 `compose_file` 存在，不要求 jar；拒绝路径穿越与链接条目 |
| `switch` | 记录原 `current` 锚点并切换 `current` | 相同 |
| `reload` | 按策略重启 | 在应用目录依次执行：<br>`docker compose -p <app> -f current/<compose_file> pull`<br>`docker compose -p <app> -f current/<compose_file> up -d --remove-orphans`<br>工作目录为 `<apps_root>/<app>`，使用 Agent 进程环境中的 `docker` CLI，不经过 sudo；子进程环境额外注入 `recipe.env`（供 Compose `${KEY}` 插值）；成功返回 `docker compose up to date` |
| `healthcheck` | 按配置间隔探测 `127.0.0.1:<port>` | 要求 Compose 将服务端口发布到宿主机 `127.0.0.1:<port>`（`ports`），否则会判为不健康 |
| `cleanup` | 清理旧版本与临时文件 | 相同 |
| `rollback` | 切回锚点版本并重启、健康检查 | 重新执行 `docker compose ... pull` 与 `up -d --remove-orphans`（同样带 `recipe.env`）；首次部署失败时执行 `docker compose ... stop` 停止容器 |
| `Stop`（首次部署失败/清理） | 停止应用 | `docker compose -p <app> -f current/<compose_file> stop`（同样带 `recipe.env`） |

Docker 相关失败均按阶段失败处理：

- `docker` 命令不存在、无 daemon 权限、Compose 语法错误、镜像拉取失败、端口冲突等 → `reload` 失败，`error` 以 `reload: ...` 开头；已切换过版本时自动回滚到锚点版本。
- 回滚本身也通过 `docker compose` 完成，回滚失败会在 `error` 中追加 `; rollback to <version> failed: ...`，`rollback.performed` 可能为 `true` 但 `rollback.healthy=false`。

### 4.4.5 运行前提

- Agent 进程用户可执行 `docker`（在 `PATH` 中）并拥有访问 Docker daemon 的权限（如加入 `docker` 用户组）；无需 root 时不要把 Docker socket 暴露给所有用户。
- 已安装 Compose v2 插件（支持 `docker compose` 子命令）。
- 服务器可访问 Compose 中引用的镜像仓库（`pull` 阶段）。
- 容器端口与 Agent 配置的 `healthcheck.port` 一致并绑定/发布到宿主机；容器内服务监听地址需允许来自宿主机回环的访问。
- Compose 项目名固定为 Agent 传入的 `<app>`（`-p <app>`），同一应用的不同版本会复用同一个 Compose 项目，`--remove-orphans` 会清理本项目不再声明的旧容器；不要与其他应用共用同一个 `app` 名。
- 卸载/停止应用可通过首次部署失败清理或部署回滚逻辑触发；运维侧没有独立的 docker 工具，如需容器运维请使用 `deploy` 角色或 `ops` 中已允许的服务重启工具（`service_restart` 调用 systemctl/sc.exe，不直接操作容器）。

---

## 5. Ops 任务规范

### 5.1 任务结构

```json
{
  "id": "job-0010",
  "attempt": 1,
  "type": "ops",
  "agent_id": "agent_1",
  "ops": {
    "mode": "llm",
    "description": "查看 /var/log/nginx 的磁盘占用"
  },
  "exp": 1799999999,
  "signature": "<base64>"
}
```

`ops` 字段：

| 字段 | 类型 | 说明 |
|---|---|---|
| `mode` | string | 必填，`llm` 或 `tool` |
| `description` | string | `llm` 模式必填，非空且长度 <= 4000 |
| `tool` | string | `tool` 模式必填，长度 <= 64，需满足名称规则 |
| `params` | object | 仅 `tool` 模式可选；JSON 序列化后 <= 16 KiB |
| `timeout_sec` | int | 可选，0–3600；0 表示使用 `runtime.job_timeout_sec` |
| `model_routing_hint` | string | 可选，长度 <= 64 |

模式约束：

- `llm` 模式禁止携带 `tool` 与 `params`。
- `tool` 模式禁止携带 `description`。
- 两种模式都必须经过安全管线；`tool` 模式仅跳过 LLM 决策步骤，不跳过安全校验/审批/审计。

### 5.2 执行阶段

阶段事件名与语义：

```
validate → dryrun（中高危/需审批且开启 dry_run_enabled）→ approval（高危）→ execute
```

1. `validate`：
   - 将输入转换为工具决策（`llm` 模式调用 LLM；`tool` 模式使用显式工具与参数）；
   - 校验工具名非空、`params` 序列化结果与推理文本不包含 `blocked_patterns`；
   - 校验工具存在；
   - 任一失败上报 `validate failed` 并终止。
2. `dryrun`：
   - 触发条件：`ops.safety.dry_run_enabled=true` 且（工具风险需要审批，或风险等级不是 `LOW`）；
   - 使用原参数附加 `dry_run=true` 调用工具；
   - Dry-run 失败则任务失败，不进入审批/执行。
3. `approval`：
   - 触发条件：工具固有风险为 `HIGH`/`CRITICAL`，或风险等级命中 `ops.safety.approval_risk_levels`；
   - 通过面板 REST 创建审批并轮询结果（见 5.4）；
   - 拒绝、超时或查询失败则任务失败，不进入执行。
4. `execute`：
   - 使用原参数（不含自动注入的 `dry_run`）调用工具；
   - 工具返回失败或错误则任务失败。

任务完成映射：

- 安全管线 `SUCCESS` → `status=succeeded`，`summary` 为工具摘要；若工具有结构化输出，额外以日志行 `output: <JSON>` 上报。
- 管线 `FAILED` → `status=failed`，`error` 为管线错误信息。

审计：每条 LLM 决策/参数校验/Dry-run/审批/执行记录写入本地 `paths.data_dir/audit.db`，阶段字段分别为 `llm_call`、`param_check`、`dryrun`、`approval`、`execute`；任务阶段事件另以 `ops` 阶段写入审计库。

### 5.3 内置工具规范

工具均由 Agent 内置 Go 实现，只接受结构化参数；没有任意 shell 字符串入口。所有路径参数必须命中 `ops.safety.whitelist_paths`。

| 工具 | 风险等级 | 参数 | 说明 |
|---|---|---|---|
| `disk_usage_check` | LOW | `path`（必填）、`top`（默认 20） | 只读统计目录文件数与 TOP N 大文件 |
| `clean_logs` | MEDIUM | `path`（必填）、`pattern`（默认 `*.log*`）、`older_than_days`（默认 7，>=1）、`dry_run`（默认 true） | 删除/预览匹配且 mtime 早于 N 天前的文件；路径必须在白名单 |
| `backup_database` | MEDIUM | `db_type`（`mysql`/`postgres`）、`host`、`port`（默认 3306，postgres 建议显式传 5432）、`database`、`user`、`password_env`、`output_dir`（白名单）、`keep_copies`（默认 7） | 调用 `mysqldump`/`pg_dump` 压缩备份并滚动清理；支持 `dry_run` |
| `service_restart` | HIGH | `service_name`、`action`（`restart`/`stop`/`start`） | 服务名必须在 `ops.safety.allowed_services` 内；始终需人工审批；支持 `dry_run`（仅预览） |

风险等级与审批：

- 工具固有风险 `HIGH`/`CRITICAL` 一律需要审批。
- `ops.safety.approval_risk_levels` 可追加需要审批的等级。
- `dry_run=true` 时工具不得产生副作用（`service_restart` 返回 `would <action> service <name>`，`backup_database` 返回预览，`clean_logs` 只统计不删除）。

### 5.4 审批协议（REST）

Agent 提交审批：

```
POST /api/agent/v1/jobs/{job_id}/approvals
Authorization: Bearer <token>
Content-Type: application/json
```

请求体：

```json
{
  "plan_hash": "<sha256 hex>",
  "tool": "service_restart",
  "params": {"service_name": "demo-svc", "action": "restart"},
  "risk_level": "HIGH",
  "action_summary": "tool=service_restart params={...}",
  "dryrun_result": "would restart service demo-svc",
  "affected_paths": ["/var/log"]
}
```

- `plan_hash`：Agent 对 `{tool, params}` 的 JSON 计算 sha256 hex（map 键排序与 Go `encoding/json` 一致）。
- 面板应答：`{"approval_id": "...", "status": "pending|approved|rejected|expired"}`。
- 幂等：相同 `job_id` + `plan_hash` 的重复提交返回已有审批记录，不新建。
- 请求要求任务属于该 Agent 且处于 `claimed`/`running` 状态。

Agent 查询审批：

```
GET /api/agent/v1/jobs/{job_id}/approvals/{approval_id}
```

应答：

```json
{"approval_id": "apr-0001", "status": "approved", "approver": "alice", "reason": "ok"}
```

Agent 轮询周期 `ops.poll_interval_sec`（默认 2s），总等待超时 `ops.approval_timeout_sec`（默认 600s）。等待期间 Agent 的租约续期协程继续运行，任务不会被面板回收。

面板审批接口：

| 端点 | 说明 |
|---|---|
| `GET /api/panel/v1/approvals` | 列出全部审批记录 |
| `POST /api/panel/v1/approvals/{id}/approve` | 同意，body 可选 `{approver, reason}` |
| `POST /api/panel/v1/approvals/{id}/reject` | 拒绝，body 可选 `{approver, reason}` |

审批记录状态：`pending` → `approved` / `rejected` / `expired`；同一审批只能决定一次。

---

## 6. 生命周期、租约与幂等

### 6.1 面板侧任务状态

```
pending → claimed → running → succeeded / failed
              ↑          │
              └──────────┘ 租约过期重派（attempt 递增）
```

- `claim` 时设置 `status=claimed`、记录 `agent_id`、`started_at`、`lease_until`；上报阶段事件或续租时进入/保持 `running`。
- `lease` 续租成功返回 204；任务不属于该 Agent、已终态或租约归属不符返回 409。
- 面板对租约过期任务：未达最大尝试次数（默认 3 次）时回到 `pending` 重新派发，并追加 `stage="lease"`、`status="failed"` 事件；连续 3 次过期判定 `failed`，错误 `lease expired <n> times`。
- 续租间隔必须小于租约时长（Agent 配置 `runtime.lease_renew_sec < runtime.lease_ttl_sec`）。

### 6.2 Agent 本地幂等与恢复

本地任务库 `paths.data_dir/deploy.db`：

- `BeginJob` 登记执行；若任务已有终态结果，重派时直接重放已存结果给面板，**不重新执行**。
- 进程异常退出时处于 `running` 的记录，启动 `New` 时被标记为 `interrupted`，面板重派后重新执行。
- 任务成功/失败终态通过 `Finish` 落库；上报失败不影响已落库结果。

### 6.3 并发与执行顺序

- 部署任务：同一 Agent 默认串行执行（部署信号量容量 1），避免并发操作应用目录。
- 运维任务：并发上限 `ops.max_concurrent`（默认 1）。
- 不同任务类型可并发（例如部署执行期间可同时执行运维任务，受各自信号量约束）。
- 审批等待不阻塞其他任务领取与执行。

---

## 7. Agent ↔ 面板 HTTP 协议

所有 Agent 请求（注册除外）携带：

```
Authorization: Bearer <agent_token>
```

任务相关端点中 `{id}` 为任务 ID；路径参数按 URL 转义。

### 7.1 注册

```
POST /api/agent/v1/register
```

请求：

```json
{
  "enrollment_token": "<一次性令牌>",
  "hostname": "web-01",
  "os": "linux",
  "arch": "amd64",
  "agent_version": "1.0.0",
  "roles": ["deploy", "ops"],
  "tags": ["env=prod"]
}
```

- `enrollment_token`、`hostname`、`os`、`arch`、`agent_version` 必填。
- `roles` 可选，缺省或空按 `["deploy"]` 处理；仅接受 `deploy`、`ops`；重复值去重。
- 令牌一次性，重复使用/未知/过期返回 401。

应答：

```json
{
  "agent_id": "agent_xxxxxxxx",
  "token": "<永久令牌>",
  "panel_public_key": "<64 位 hex>",
  "heartbeat_interval_sec": 15
}
```

Agent 将 `token` 与身份（`agent_id`、`panel_url`、`panel_public_key`）持久化到 `paths.data_dir`，后续重启不再注册。

### 7.2 心跳

```
POST /api/agent/v1/heartbeat
```

请求：

```json
{
  "ts": 1799999999,
  "metrics": {
    "cpu_percent": 12.5,
    "mem_percent": 40.1,
    "load1": 0.4,
    "uptime_sec": 99,
    "disks": [{"mount": "/", "used_percent": 30.0, "total_bytes": 100, "free_bytes": 70}]
  },
  "running_job_id": "job-0001",
  "running_job_ids": ["job-0001", "job-0004"],
  "roles": ["deploy", "ops"]
}
```

- `running_job_id` 保留兼容（为运行中任务 ID 列表中的第一个）；`running_job_ids` 为当前全部运行中任务。
- 心跳中的 `roles` 非空时更新面板侧节点角色；Agent 修改角色配置重启后无需重新注册。
- 应答：`{"heartbeat_interval_sec": 15}`。

### 7.3 领取任务

```
POST /api/agent/v1/jobs/claim?wait=25
```

- `wait` 为长轮询最长挂起秒数，范围 0–25（默认 25）。
- 无任务时挂起至 `wait` 后返回 `204 No Content`。
- 有任务时返回 `200` 与带签名的任务信封（第 2、3 节）；面板必须按节点角色过滤，不派发角色之外类型的任务。
- 面板应在待领任务中优先按创建顺序选择；租约过期任务应先回收再派发。

### 7.4 续租 / 事件 / 日志 / 完成

| 端点 | 方法 | 请求体 | 成功应答 |
|---|---|---|---|
| `/api/agent/v1/jobs/{id}/lease` | POST | 无 | 204 |
| `/api/agent/v1/jobs/{id}/events` | POST | `Event` | 204 |
| `/api/agent/v1/jobs/{id}/logs` | POST | `{"lines": ["..."]}` | 204 |
| `/api/agent/v1/jobs/{id}/complete` | POST | `CompleteRequest` | 204 |

`Event`：

```json
{"stage": "healthcheck", "status": "failed", "at": 1799999999000, "message": "http 503"}
```

- `stage`：deploy 使用 `precheck/download/unpack/switch/reload/healthcheck/cleanup/rollback`；ops 使用 `validate/dryrun/approval/execute`。
- `status`：`started` / `succeeded` / `failed`。
- `at` 为毫秒时间戳；缺省由面板补齐。

`CompleteRequest`：

```json
{
  "status": "failed",
  "summary": "",
  "error": "healthcheck: not healthy after 15 attempts: http 503",
  "rollback": {"performed": true, "version": "1.0.1", "healthy": true},
  "started_at": 1799999990000,
  "finished_at": 1799999999000
}
```

- `status` 只能为 `succeeded` 或 `failed`（否则返回 400）。
- `rollback` 仅部署任务失败且触发回滚时出现。
- 配置 `runtime.job_timeout_sec` 或任务 `ops.timeout_sec` 超时按 `failed` 上报。
- 日志：单个任务保留最近 **2000 行**。
- 非任务归属 Agent、任务已终态等冲突返回 409。

### 7.5 制品下载

```
GET /api/agent/v1/artifacts/{artifact_id}/download
Authorization: Bearer <token>
```

- 任务中 `artifact.download_url` 必须是完整的 `http(s)://` URL（含 host）；Agent 直接访问该地址并携带 `Authorization: Bearer <token>`。
- 面板生成任务时使用 `PANEL_PUBLIC_URL`（若配置）或当前 HTTP 请求来源地址拼接完整 URL，例如 `https://panel.example:8081/api/agent/v1/artifacts/<id>/download`。
- 下载过程边写盘边算 sha256，并与 `artifact.sha256`、`artifact.size` 比对；不一致失败且不产生切换副作用。

### 7.6 错误应答约定

错误统一返回 JSON：

```json
{"error": "description"}
```

常见状态码：

| 状态码 | 含义 |
|---|---|
| 400 | 请求体非法/参数缺失/字段校验失败 |
| 401 | Agent 令牌缺失或无效 |
| 404 | 任务/审批不存在 |
| 409 | 任务不属于该 Agent、任务非活动状态、审批已决定等冲突 |
| 204 | 无内容（成功但无响应体，或 claim 无任务） |

---

## 8. 面板侧接口（供运维人员/控制台调用）

### 8.1 通用任务

| 端点 | 说明 |
|---|---|
| `GET /api/panel/v1/jobs` | 任务列表（deploy + ops） |
| `GET /api/panel/v1/jobs/{id}` | 任务详情（含阶段事件、结果、payload） |
| `POST /api/panel/v1/ops-tasks` | 创建运维任务，body 为 `OpsTask`（见 5.1） |
| `POST /api/panel/v1/deployments` | 创建部署任务，body 含 `app/version/artifact/recipe` |
| `GET /api/panel/v1/deployments` | 部署任务列表 |
| `GET /api/panel/v1/deployments/{id}` | 部署任务详情 |
| `GET /api/panel/v1/deployments/{id}/logs` | 任务日志 |
| `GET /api/panel/v1/nodes` | 节点列表（含角色、状态、最近指标） |
| `GET /api/panel/v1/approvals` | 审批列表 |
| `POST /api/panel/v1/approvals/{id}/approve` | 同意审批 |
| `POST /api/panel/v1/approvals/{id}/reject` | 拒绝审批 |

`mockpanel`（demo/测试内置面板）另提供兼容端点：

| 端点 | 说明 |
|---|---|
| `POST /api/panel/v1/deployments` | body `{app, version}`，从制品目录创建部署任务 |
| `GET /api/panel/v1/deployments` / `/{id}` / `/{id}/logs` | 任务查询（包含 ops 任务） |
| `GET /api/panel/v1/approvals` | 审批列表 |
| `POST /api/panel/v1/approvals/{id}/approve|reject` | 审批决定 |
| `GET /api/panel/v1/nodes` / `artifacts` | 节点、制品列表 |

---

## 9. 配置前置条件（任务执行相关）

| 配置 | 影响 |
|---|---|
| `agent.roles` | 决定接受的任务类型 |
| `runtime.job_timeout_sec` | 部署与默认运维任务执行超时 |
| `runtime.lease_ttl_sec` / `runtime.lease_renew_sec` | 任务租约与续租；续租间隔须小于租约 |
| `ops.max_concurrent` | 运维任务并发上限 |
| `ops.approval_timeout_sec` / `ops.poll_interval_sec` | 审批等待总超时与轮询间隔 |
| `ops.safety.whitelist_paths` | 启用 ops 时必填，绝对路径；所有路径参数的准入前缀 |
| `ops.safety.blocked_patterns` | 参数/推理文本黑名单（子串匹配） |
| `ops.safety.approval_risk_levels` | 追加需要人工审批的风险等级 |
| `ops.safety.allowed_services` | `service_restart` 服务名白名单；空白名单禁止重启 |
| `ops.safety.dry_run_enabled` | 是否对中高危/需审批任务先做 Dry-run |
| `ops.llm.*` | `llm` 模式所需模型配置；未配置时 `llm` 任务失败，`tool` 任务不受影响 |
| `paths.secrets_dir` | 部署 recipe `env_files` 的允许目录（同时是密钥目录） |

---

## 10. 示例：完整闭环

部署任务（摘要）：

```json
{
  "id": "job-0001",
  "attempt": 1,
  "type": "deploy",
  "agent_id": "agent_1",
  "app": "mock-app",
  "version": "1.0.0",
  "artifact": {
    "id": "mock-app@1.0.0",
    "sha256": "...",
    "size": 2360,
    "download_url": "http://127.0.0.1:18090/api/agent/v1/artifacts/mock-app@1.0.0/download"
  },
  "recipe": {
    "executor": "host",
    "host": {"strategy": "process", "jar": "app.jar"},
    "healthcheck": {"type": "http", "port": 18091, "path": "/actuator/health", "interval_sec": 1, "retries": 15},
    "precheck": {"min_free_disk_mb": 64},
    "retain_releases": 3
  },
  "exp": 1799999999,
  "signature": "..."
}
```

ops 任务（显式工具）：

```json
{
  "id": "job-0004",
  "attempt": 1,
  "type": "ops",
  "agent_id": "agent_1",
  "ops": {"mode": "tool", "tool": "disk_usage_check", "params": {"path": "/opt/apps", "top": 5}},
  "exp": 1799999999,
  "signature": "..."
}
```

高危 ops 任务（审批拒绝示例结果）：

- 阶段事件：`validate:succeeded` → `dryrun:succeeded` → `approval:failed ("approval rejected: <reason>")`
- 不会出现 `execute:started`
- 终态：`status=failed`，`error` 包含 `approval rejected`
