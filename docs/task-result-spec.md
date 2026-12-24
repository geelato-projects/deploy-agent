# 任务执行结果与过程数据返回规范（Task Result & Process Data Specification）

版本：v1（2026-12-24）

本文档定义 Agent 执行任务过程中向控制面板返回的**过程数据**与**最终执行结果**的字段、格式、时序、校验与失败语义，以及面板查询端对应的返回结构。任务本身的字段、签名和校验见 [task-spec.md](task-spec.md)。

---

## 1. 范围与术语

| 术语 | 说明 |
|---|---|
| 过程数据（Process Data） | 任务执行期间持续返回的数据：租约续期、阶段事件、日志、高危操作审批 |
| 执行结果（Result） | 任务终态时通过 `complete` 接口一次性返回的数据，对应 `CompleteRequest` |
| Agent | 部署/运维 Agent，主动出站调用面板接口 |
| 面板 | Geelato 控制面板，接收过程数据与结果并提供查询接口 |
| 终态 | `succeeded` 或 `failed` |
| 终态结果 | 最终通过 `complete` 提交、并与 Agent 本地 `result.json` 一致的结果 |

过程数据与执行结果的职责边界：

- **阶段事件**表达“执行到哪一步、该步骤成功还是失败”，用于时间线与状态机；
- **日志**表达“执行细节”，用于查看命令输出、健康检查尝试、工具输出等，不用于驱动状态；
- **执行结果**表达“整个任务最终成功还是失败、摘要、错误、回滚信息”，是终态的唯一依据；
- **审批数据**仅用于高危运维操作的人工审批流程；
- **租约续期**维持任务归属，不属于业务进度。

---

## 2. 传输与通用约定

### 2.1 请求约定

- 所有过程数据与结果上报均使用 HTTPS/HTTP JSON，路径前缀为 `/api/agent/v1/jobs/{job_id}`。
- 请求必须携带 Agent 永久令牌：
  ```
  Authorization: Bearer <agent_token>
  ```
- 带请求体的接口必须设置：
  ```
  Content-Type: application/json
  ```
- `{job_id}` 为任务 ID，路径参数按 URL 编码；任务 ID 需满足名称规则 `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`。
- 面板当前请求体上限为 **1 MiB**；事件、日志、审批、结果请求体都不能超过该上限。大批量日志应拆分为多次小请求。
- 时间字段：
  - Agent 返回的时间戳（`Event.at`、`CompleteRequest.started_at`、`CompleteRequest.finished_at`）均为 **Unix 毫秒整数（int64）**；
  - 任务 `exp` 仍为 Unix 秒（见 task-spec）；
  - 面板查询接口返回的 `created_at`、`started_at`、`finished_at` 等为 ISO 8601 UTC 字符串（`...Z`）。
- 编码：UTF-8 JSON；字符串中的换行使用 `\n` 转义，不做额外包装。

### 2.2 响应约定

| HTTP 状态 | 语义 |
|---|---|
| `200` | 查询成功，返回 JSON |
| `201` | 创建成功（如创建审批） |
| `204` | 上报成功，无响应体（事件/日志/续租/完成/审批决定） |
| `400` | 请求体或字段非法 |
| `401` | Agent 令牌缺失、无效或节点不存在 |
| `404` | 资源不存在（审批、日志所属任务等） |
| `409` | 任务不属于当前 Agent、任务已终态、租约归属冲突或审批状态冲突 |
| `500` | 面板内部错误 |

错误响应体统一为：

```json
{"error": "description"}
```

Agent 处理原则：

- 事件、日志、续租上报失败只记录本地告警，**不中断任务执行**；任务结果仍应尝试上报。
- 终态 `complete` 上报失败时保留本地终态结果；同一任务重派时优先重放本地已存结果（见第 7 节）。
- 单次事件/日志/结果上报使用独立于任务取消的短超时上下文（当前实现约 15 秒），任务超时或 Agent 退出时仍会尽力送达最后一条数据。

---

## 3. 数据交互总览

```text
claim（领取任务，200）
   │
   ├── lease（续租，执行期间周期调用）
   ├── events（阶段事件，多个）
   ├── logs（执行日志，可多次、可批量）
   ├── approvals（高危运维：创建审批 + 轮询状态）
   │
   └── complete（终态执行结果）
```

- 执行中的阶段事件到达后，面板会将任务状态置为 `running`（`claimed → running`）。
- 任务终态后不再接受阶段事件、续租和审批创建（返回 `409`）。
- `complete` 只能成功提交一次；同一任务已终态后再次提交返回 `409`。

---

## 4. 过程数据返回规范

### 4.1 租约续期

```text
POST /api/agent/v1/jobs/{job_id}/lease
```

请求：无请求体。

响应：

- `204`：续租成功，面板刷新该任务的 `lease_until`，并确保任务状态为 `running`。
- `401`：Agent 令牌无效。
- `409`：任务不属于当前 Agent、任务已终态或当前不处于活动状态。

说明：

- Agent 在任务开始执行后按 `runtime.lease_renew_sec` 周期续租，租约时长为 `runtime.lease_ttl_sec`，必须满足 `lease_renew_sec < lease_ttl_sec`。
- 等待执行槽位、等待审批期间同样持续续租。
- 验签失败、角色不匹配、重放已终态等直接返回结果的路径不会启动续租循环。

### 4.2 阶段事件（Event）

```text
POST /api/agent/v1/jobs/{job_id}/events
```

请求体：

```json
{
  "stage": "download",
  "status": "succeeded",
  "at": 1798103194598,
  "message": "java-demo@1.0.0 → /opt/geelato/apps/java-demo/incoming/job-1.part (12345 bytes)"
}
```

字段：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `stage` | string | 是 | 阶段名，取值范围见 4.2.1 |
| `status` | string | 是 | `started` / `succeeded` / `failed` |
| `at` | int64 | 建议必填 | Unix 毫秒时间戳；缺失或为 `0` 时面板以接收时间补齐 |
| `message` | string | 是（可为空串） | 阶段结果摘要或失败原因；`started` 通常为空串；不得包含密钥明文 |

响应：

- `204`：接收成功。
- `400`：请求体缺失或非对象。
- `401`：Agent 令牌无效。
- `409`：任务不属于当前 Agent，或任务已不在活动状态（已终态）。

#### 4.2.1 阶段名与状态序列

**部署任务（`type=deploy`）**

固定阶段顺序：

```text
precheck → download → unpack → switch → reload → healthcheck → cleanup
```

- 每个阶段先上报 `started`，随后上报且仅上报一次 `succeeded` 或 `failed`。
- 任一阶段 `failed` 后不再继续后续阶段。
- `switch` 成功之后（`reload`、`healthcheck`、`cleanup`）任一阶段失败会进入 `rollback` 阶段：
  - `rollback` 上报 `started`，随后 `succeeded` 或 `failed`；
  - 首次部署没有历史版本时，`rollback` 上报 `failed`，`message` 为 `no previous version to roll back to`。
- 正常成功阶段序列示例：

```text
precheck:started
precheck:succeeded
download:started
download:succeeded
unpack:started
unpack:succeeded
switch:started
switch:succeeded
reload:started
reload:succeeded
healthcheck:started
healthcheck:succeeded
cleanup:started
cleanup:succeeded
```

**卸载任务（`type=uninstall`）**

固定阶段顺序：

```text
precheck → stop → remove
```

- 同样每个阶段 `started` → `succeeded` / `failed`。
- 卸载没有 `rollback` 阶段；`stop` 失败后不执行 `remove`。
- 目标应用目录不存在时仍视为成功（幂等）。

**运维任务（`type=ops`）**

阶段顺序：

```text
validate → dryrun（按条件）→ approval（按条件）→ execute
```

- `validate`：工具决策（`llm`）或显式工具校验（`tool`）、参数校验、工具存在性校验；失败则任务失败。
- `dryrun`：仅当 `ops.safety.dry_run_enabled=true` 且工具风险等级需要审批或风险等级不为 `LOW` 时执行；`started` → `succeeded`/`failed`。
- `approval`：仅当工具固有风险为 `HIGH`/`CRITICAL` 或风险等级命中 `ops.safety.approval_risk_levels` 时执行；请求人工审批并轮询结果：
  - 审批通过：`approval:succeeded`，`message` 形如 `approved by <approver>`；
  - 审批拒绝/过期/等待超时/请求失败：`approval:failed`，任务终止。
- `execute`：真正执行工具；仅当前序步骤全部成功后出现。
- 审批被拒绝时不会出现 `execute:started`；失败任务的阶段时间线止于失败的阶段。

**面板生成的租约事件**

面板在租约过期时可能向任务时间线追加自身事件，不来自 Agent：

```json
{"stage": "lease", "status": "failed", "at": 1798103199000, "message": "lease expired, attempt 2"}
```

连续 3 次租约过期（默认最大尝试次数）后，面板直接判定任务 `failed`，并写入错误 `lease expired 3 times`；该路径不会收到 Agent 的 `complete`。

#### 4.2.2 顺序、重试与幂等

- 面板按接收顺序将事件追加到任务的 `events_json`，不保证跨请求重排，也不做去重。
- Agent 应保证同一逻辑阶段只发送一次 `started` 与一次终态事件；
- 若网络重试导致重复事件，面板会按到达顺序保留重复项，消费方需以最后一条有效状态为准；
- `at` 建议使用实际发生时间；面板不校验事件时间单调递增。
- 事件只应携带上述四个字段；面板当前不会因附加字段拒绝，但额外字段不保证被使用或保留。

### 4.3 执行日志（Logs）

```text
POST /api/agent/v1/jobs/{job_id}/logs
```

请求体：

```json
{
  "lines": [
    "healthcheck 1/15: http 503",
    "download java-demo@1.0.0 bytes=12345"
  ]
}
```

字段：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `lines` | string[] | 是 | 日志行数组；必须每个元素都是字符串；单次请求体不超过面板 1 MiB 上限 |

响应：

- `204`：接收成功。
- `400`：`lines` 不是数组，或存在非字符串元素。
- `401`：Agent 令牌无效。
- `409`：任务不存在或不属于当前 Agent。

存储与返回规则：

- 面板按到达顺序追加日志行，单个任务只保留**最近 2000 行**；超出时从最旧的行开始丢弃。
- 日志按纯文本行保存，不解析结构化字段；Agent 当前每次 `reporter.Log(line)` 发送单行，也允许调用方一次批量发送多行。
- 日志中禁止输出密钥明文：`recipe.env` 与制品内 `run.env` 属于公开任务数据，不得存放密钥，密钥应放入 `env_files`；`env_files` 的取值必须脱敏（Agent 当前实现将长度 >= 4 的取值替换为 `***`）；运维工具输出也应由工具自身避免回显敏感数据。
- 日志与事件相互独立：日志不会自动推进状态机，阶段状态必须以 `events` 为准。

### 4.4 高危运维审批（Approval）

#### 4.4.1 创建审批

```text
POST /api/agent/v1/jobs/{job_id}/approvals
```

请求体：

```json
{
  "task_id": "job-0004",
  "agent_id": "agent_xxxxxxxx",
  "plan_hash": "<64 位或摘要哈希>",
  "tool": "service_restart",
  "params": {"service_name": "nginx", "action": "restart"},
  "risk_level": "HIGH",
  "action_summary": "restart service nginx",
  "dryrun_result": "dry-run: would restart nginx",
  "affected_paths": ["/etc/nginx"]
}
```

字段：

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `plan_hash` | string | 是 | 操作计划摘要（非空）；相同任务 + 相同 `plan_hash` 复用已有审批，不重复创建 |
| `tool` | string | 是 | 工具名 |
| `params` | object | 否 | 工具参数 |
| `risk_level` | string | 否 | 风险等级，如 `LOW` / `MEDIUM` / `HIGH` / `CRITICAL` |
| `action_summary` | string | 否 | 操作摘要 |
| `dryrun_result` | string | 否 | Dry-run 结果 |
| `affected_paths` | string[] | 否 | 受影响路径 |
| `task_id` / `agent_id` | string | 否 | 请求体中的值不参与路由，面板以路由 `{job_id}` 与认证 Agent 为准 |

响应：

- `201`：
  ```json
  {
    "approval_id": "apr-0123456789ab",
    "status": "pending"
  }
  ```
  `status` 可能为 `pending`、`approved`、`rejected`、`expired`（复用已决定审批时直接返回其当前状态）。
- `400`：缺少 `plan_hash` 或 `tool`。
- `401`：Agent 令牌无效。
- `409`：任务不属于当前 Agent，或任务已不在活动状态。

#### 4.4.2 查询审批状态

```text
GET /api/agent/v1/jobs/{job_id}/approvals/{approval_id}
```

成功响应 `200`：

```json
{
  "approval_id": "apr-0123456789ab",
  "status": "approved",
  "approver": "ops-user",
  "reason": "approved for maintenance window"
}
```

- `status`：`pending`、`approved`、`rejected`、`expired`。
- `approver`、`reason` 在未决定时可能省略或为空。
- `401`：Agent 令牌无效。
- `404`：审批不存在、不属于该任务，或不属于当前 Agent。

Agent 轮询与超时：

- 轮询间隔：`ops.poll_interval_sec`（默认 2 秒）。
- 等待超时：`ops.approval_timeout_sec`（默认 600 秒）。
- 等待期间任务租约照常续期，操作不阻塞其他任务领取与执行（仍受 `ops.max_concurrent` 限制）。
- 超时、查询失败、审批拒绝/过期都会使任务失败，不进入 `execute`。

#### 4.4.3 面板人工审批接口

| 端点 | 说明 |
|---|---|
| `GET /api/panel/v1/approvals` | 列出审批记录 |
| `POST /api/panel/v1/approvals/{approval_id}/approve` | 同意审批，body 可选 `{approver, reason}` |
| `POST /api/panel/v1/approvals/{approval_id}/reject` | 拒绝审批，body 可选 `{approver, reason}` |

- 审批列表项字段：`approval_id`、`job_id`、`agent_id`、`plan_hash`、`tool`、`request`、`status`、`approver`、`reason`、`created_at`、`decided_at`。
- 决定审批成功返回 `204`；审批不存在或已决定返回 `409`，body 为 `{"error":"..."}`。
- 同一审批只能决定一次；`approved` / `rejected` 后状态不可变。

---

## 5. 执行结果返回规范（CompleteRequest）

### 5.1 上报端点

```text
POST /api/agent/v1/jobs/{job_id}/complete
```

请求体为执行结果对象：

```json
{
  "status": "succeeded",
  "summary": "java-demo 1.0.0 deployed, healthcheck passed",
  "error": "",
  "started_at": 1798103194598,
  "finished_at": 1798103198059
}
```

失败且发生回滚时：

```json
{
  "status": "failed",
  "summary": "",
  "error": "healthcheck: not healthy after 3 attempts: http 503",
  "rollback": {
    "performed": true,
    "version": "1.0.0",
    "healthy": true
  },
  "started_at": 1798103194598,
  "finished_at": 1798103199059
}
```

### 5.2 字段定义

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `status` | string | 是 | 终态，只允许 `succeeded` 或 `failed` |
| `summary` | string | 是（可为空串） | 成功摘要；失败时通常为空串 |
| `error` | string | 是（可为空串） | 失败原因；成功时必须为空串 |
| `rollback` | object | 否 | 仅部署失败且触发回滚流程时出现；其他情况省略 |
| `rollback.performed` | bool | 条件必填 | 是否已把 `current` 切回旧版本 |
| `rollback.version` | string | 条件必填 | 回滚目标版本；`performed=false` 时为空串 |
| `rollback.healthy` | bool | 条件必填 | 回滚后健康检查是否通过 |
| `started_at` | int64 | 是 | Agent 侧任务执行开始时间（Unix 毫秒） |
| `finished_at` | int64 | 是 | Agent 侧任务终态时间（Unix 毫秒），应满足 `finished_at >= started_at` |

字段语义：

- `status` 是唯一状态依据；面板只接受 `succeeded` / `failed`。
- 成功任务必须提供非空 `summary`（部署/卸载/运维的摘要生成规则见 5.5），`error` 为空。
- 失败任务应提供非空 `error`；失败原因按阶段/管线规则生成（见 5.4）。
- `rollback` 由 Agent 内部状态决定：
  - 成功任务：省略；
  - `switch` 之前失败：省略；
  - `switch` 之后失败并进入回滚阶段：总是返回对象；
  - 首次部署失败没有旧版本：`{"performed":false,"version":"","healthy":false}`；
  - 切回旧版本成功但健康检查失败：`performed=true`，`healthy=false`，并在 `error` 中追加回滚失败说明；
  - 切回旧版本并健康检查通过：`performed=true`，`healthy=true`。
- 结果对象的 `started_at` / `finished_at` 为 Agent 执行时钟；面板查询接口顶层的 `started_at` / `finished_at` 来自面板任务记录（claim 时间与面板接收/判定终态时间），两者用途不同（见第 6 节）。

### 5.3 上报响应与终态约束

| 状态 | 条件 | 响应 |
|---|---|---|
| 成功提交 | 任务归属当前 Agent 且处于 `claimed` / `running`，`status` 合法 | `204` |
| 请求非法 | `status` 不是 `succeeded` / `failed` | `400` `{"error":"status must be succeeded or failed"}` |
| 令牌无效 | 无 Bearer 或令牌无效 | `401` |
| 归属/状态冲突 | 任务不属于当前 Agent，或任务已终态 | `409` `{"error":"job does not belong to this agent or is already finished"}` |

- 面板收到合法 `complete` 后：
  1. 将任务状态更新为结果 `status`；
  2. 保存结果 JSON 到任务记录；
  3. 将任务顶层 `finished_at` 标记为面板接收时间；
  4. 若任务属于发布执行（`execution_id` 非空），立即聚合执行状态：
     - 所有节点任务均 `succeeded` → 执行 `succeeded`；
     - 任一节点任务 `failed` → 执行 `failed`，执行 `error` 为 `<node_id>: <失败详情>`（失败详情取结果 `error`，为空时用 `failed`）；
     - 仍有未终态任务 → 执行保持 `running`。
- 同一任务终态后再次 `complete` 返回 `409`；Agent 不应无限重试同一终态任务。
- 面板不校验 `summary` / `error` / `rollback` 的内部类型；生产实现应按本规范发送，便于查询端稳定展示。

### 5.4 失败错误格式与拒绝对应

#### 5.4.1 部署/卸载错误

- 阶段失败：`<stage>: <message>`，例如：
  - `precheck: env file /etc/geelato/secrets/demo.env: no such file or directory`
  - `download: sha256 mismatch: panel says ..., downloaded ...`
  - `unpack: artifact has no compose.yaml`
  - `healthcheck: not healthy after 3 attempts: http 503`
  - `stop: docker compose ... stop: exit status 1: ...`
- 若失败阶段带有回滚且回滚过程出现额外问题，`error` 追加：
  - `; rollback to <version> failed: <reason>`
  - `; rolled back to <version> but restart failed: <reason>`
  - `; rolled back to <version> but healthcheck failed: <reason>`

#### 5.4.2 运维错误

- 安全管线失败的消息直接作为 `error`，例如：
  - `param check failed: params contain blocked pattern`
  - `dry-run failed: ...`
  - `approval rejected: <reason>`
  - `approval request failed: <...>`
  - `tool reported failure` 或工具返回的失败摘要；
  - `approver not configured for high-risk task`。
- 审批被拒绝时：`status=failed`，`error` 包含 `approval rejected`，且阶段时间线中没有 `execute:started`。

#### 5.4.3 任务级拒绝与无法执行

| 情形 | `status` | `error` 示例 | 说明 |
|---|---|---|---|
| 签名过期 | `failed` | `rejected: job signature expired` | 不执行 |
| 签名不匹配 | `failed` | `rejected: job signature invalid` | 不执行 |
| 角色不匹配 | `failed` | `rejected: job type "ops" is not allowed for agent roles [deploy]` | 不执行 |
| 本地记录失败（异常） | 无正常结果返回 | — | 面板租约过期后按重派/失败机制处理 |
| 租约连续过期 | 面板判定 `failed` | `lease expired <n> times` | 由面板生成，非 Agent `complete` |

- 签名/角色拒绝的 `started_at` 与 `finished_at` 均取当前毫秒时间，通常无阶段事件与日志上报。
- 对已本地完成的任务被重派时，Agent 直接重放本地已保存的 `CompleteRequest`，不重新执行任务。

### 5.5 各任务类型的结果摘要

| 任务类型 / 运行方式 | 成功 `summary` | 说明 |
|---|---|---|
| 部署（process/systemd/docker） | `<app> <version> deployed, healthcheck passed` | 所有阶段（含 cleanup）成功后生成 |
| 卸载 | `<app> uninstalled (was <prev_version>)`；无历史版本时 `<app> uninstalled` | 幂等成功 |
| 运维 `tool` / `llm` | 工具返回的 `Summary`（如 `scanned ...`） | 若工具有结构化输出，额外通过日志上报 `output: <JSON>` |
| 失败 | 空串 `""` | 失败信息放 `error` |

### 5.6 典型结果示例

**部署成功：**

```json
{
  "status": "succeeded",
  "summary": "java-demo 1.0.0 deployed, healthcheck passed",
  "error": "",
  "started_at": 1798103194598,
  "finished_at": 1798103198059
}
```

**部署升级失败并回滚成功：**

```json
{
  "status": "failed",
  "summary": "",
  "error": "healthcheck: not healthy after 3 attempts: http 503",
  "rollback": {
    "performed": true,
    "version": "1.0.0",
    "healthy": true
  },
  "started_at": 1798103194598,
  "finished_at": 1798103199059
}
```

**首次部署失败（无历史版本）：**

```json
{
  "status": "failed",
  "summary": "",
  "error": "healthcheck: not healthy after 3 attempts: http 503",
  "rollback": {
    "performed": false,
    "version": "",
    "healthy": false
  },
  "started_at": 1798103194598,
  "finished_at": 1798103199059
}
```

**卸载成功：**

```json
{
  "status": "succeeded",
  "summary": "java-demo uninstalled (was 1.0.0)",
  "error": "",
  "started_at": 1798103194598,
  "finished_at": 1798103195200
}
```

**运维成功：**

```json
{
  "status": "succeeded",
  "summary": "scanned 128 files under /opt/geelato/apps, top 5 listed",
  "error": "",
  "started_at": 1798103194598,
  "finished_at": 1798103195200
}
```

**运维审批被拒绝：**

```json
{
  "status": "failed",
  "summary": "",
  "error": "approval rejected: not allowed in business hours",
  "started_at": 1798103194598,
  "finished_at": 1798103196200
}
```

对应的过程数据时间线：

```text
validate:started
validate:succeeded
dryrun:started
dryrun:succeeded
approval:started
approval:failed   message="approval rejected: not allowed in business hours"
```

（无 `execute:started`）

**签名拒绝：**

```json
{
  "status": "failed",
  "summary": "",
  "error": "rejected: job signature invalid",
  "started_at": 1798103194598,
  "finished_at": 1798103194598
}
```

---

## 6. 面板查询端返回结构

以下为面板提供给人/控制台的查询结构，供前端、CLI、脚本读取 Agent 上报数据。

### 6.1 任务视图 JobView

`GET /api/panel/v1/jobs`、`GET /api/panel/v1/jobs/{id}`、`GET /api/panel/v1/deployments`、`GET /api/panel/v1/deployments/{id}` 返回任务视图：

```json
{
  "id": "job-20261224",
  "type": "deploy",
  "status": "succeeded",
  "agent_id": "agent_xxxxxxxx",
  "node_id": "node_xxxxxxxx",
  "execution_id": "exec_xxxxxxxx",
  "attempt": 1,
  "created_at": "2026-12-24T08:00:00.000Z",
  "started_at": "2026-12-24T08:00:01.000Z",
  "finished_at": "2026-12-24T08:00:20.000Z",
  "summary": "java-demo 1.0.0 deployed, healthcheck passed",
  "error": "",
  "rollback": {"performed": true, "version": "1.0.0", "healthy": true},
  "stages": [
    {"stage": "precheck", "status": "started", "at": 1798103194598, "message": ""},
    {"stage": "precheck", "status": "succeeded", "at": 1798103194600, "message": "free disk 88931 MB"}
  ],
  "payload": {
    "app": "java-demo",
    "version": "1.0.0",
    "artifact": {},
    "recipe": {}
  }
}
```

说明：

- `status`：`pending` / `claimed` / `running` / `succeeded` / `failed`。
- `agent_id`、`node_id`、`execution_id`、`started_at`、`finished_at` 在未产生时可省略或为 `null`。
- `summary`、`error`：仅当结果中存在对应字符串时出现。
- `rollback`：仅当结果中 `rollback` 非空时出现。
- `stages`：任务过程事件数组，来自 Agent 的 `events` 与面板生成的 `lease` 事件；按到达顺序返回。
- `payload`：仅 `GET /api/panel/v1/jobs/{id}`（详情）返回，列表接口不返回。
- 日志不包含在 `JobView` 中，需通过日志端点单独查询。
- 面板顶层 `started_at` / `finished_at` 与结果中的 Agent 时间戳分别存储；当前查询视图的顶层时间来自面板任务记录。

### 6.2 发布执行详情

`GET /api/panel/v1/executions/{execution_id}`：

```json
{
  "execution": {
    "id": "exec_xxxxxxxx",
    "seq": 1,
    "task_id": "task_xxxxxxxx",
    "op": "deploy",
    "artifact_ref": "java-demo@1.0.0",
    "status": "succeeded",
    "trigger": "manual",
    "rollback_of": null,
    "created_by": "console",
    "created_at": "2026-12-24T08:00:00.000Z",
    "finished_at": "2026-12-24T08:00:20.000Z",
    "error": null
  },
  "jobs": [
    {
      "id": "job-20261224",
      "type": "deploy",
      "status": "succeeded",
      "node_id": "node_xxxxxxxx",
      "stages": [],
      "summary": "java-demo 1.0.0 deployed, healthcheck passed",
      "error": ""
    }
  ]
}
```

- `execution.status`：`running` / `succeeded` / `failed`。
- `execution.error`：任一节点任务失败时为 `<node_id>: <失败详情>`，否则为 `null`。
- 一次发布按目标节点生成多个任务；任一节点失败即执行失败，全部成功才成功。

### 6.3 日志查询

| 端点 | 返回 | 说明 |
|---|---|---|
| `GET /api/panel/v1/deployments/{job_id}/logs` | `{"id": "<job_id>", "lines": ["..."]}` | 仅部署类任务；任务不存在或不是 `deploy` 时 `404` |
| `GET /api/panel/v1/executions/{execution_id}/jobs/{job_id}/logs` | `{"id": "<job_id>", "lines": ["..."]}` | 任务必须属于该发布执行；否则 `404` |

- 返回的 `lines` 为面板保留的最近最多 2000 行日志，顺序与上报到达顺序一致。
- 不存在的任务不创建空日志数组；执行详情子路由在不存在时返回 `404`。

---

## 7. 幂等、重试与本地归档

### 7.1 面板重派与 Agent 重放

- 租约过期且未达到最大尝试次数（3 次）时，面板将任务重置为 `pending` 并递增 `attempt`，重新派发；旧执行尝试中未送达的事件/结果可能缺失。
- 同一 `job_id` 若 Agent 本地已有终态结果（`deploy.db` 已 `Finish`），重派时 Agent **不重新执行**，直接把本地保存的 `CompleteRequest` 重放给面板。
- `complete` 成功提交一次后再次提交返回 `409`；因此 Agent 不应针对同一活动任务无限重试终态上报，依赖面板重派与本地重放机制保持一致性。
- 事件、日志上报失败不阻塞任务；最终一致性以终态结果和任务记录为准。

### 7.2 Agent 本地归档（与返回数据一致）

每次 Agent 处理一个任务，在 `<paths.data_dir>/jobs/<yyyyMMdd-HHmmss>-<随机hex>/` 下写入：

| 文件 | 内容 |
|---|---|
| `job.json` | 面板下发的原始任务协议（含签名；重放/无原文时按解码结构序列化） |
| `agent.log` | Agent 自身处理日志（领取、验签/拒绝、重放、开始/结束、续租、上报结果等） |
| `task.log` | 任务执行过程日志（阶段事件和任务日志，含脱敏后的内容） |
| `result.json` | 最终执行结果，结构与本文档 `CompleteRequest` 一致 |

- 目录权限 `0700`，文件权限 `0600`；`result.json` 原子写入。
- `task.log` 中阶段事件行为：
  ```text
  2026-12-24T17:05:58+08:00 stage=precheck status=succeeded message=...
  ```
- 调试模式（`deploy-agent debug --dir DIR`）在指定任务目录写出 `agent.log`、`task.log`、`result.json`，不向面板上报；其 `result.json` 与 `CompleteRequest` 结构一致。
- 归档写入失败只记录告警，不影响上报数据与任务执行。

---

## 8. 兼容性与变更规则

- 当前协议版本：v1（任务字段见 task-spec，本文档定义结果与过程数据）。
- 字段扩展遵循向后兼容：新增可选字段时旧版本消费方应忽略未知字段；删除或改变既有字段语义需要升版本。
- `status`、`stage`、`approval.status` 的枚举值是状态机契约，新增值必须同步更新本文档、task-spec、Agent 与面板实现。
- `download_url` 必须为完整 `http(s)` URL 的约束见 task-spec（调试模式例外）。
- 锁文件/数据库结构变更与协议变更分开管理；协议字段变更需同步补充 Agent 与面板的契约测试。
