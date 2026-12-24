# Geelato Deploy / Ops Agent

装在目标机器上的统一 Agent：**部署应用** + **执行运维任务**。主动出站连接控制面板领取任务，自身不监听任何端口；一个进程可通过配置承载一个或多个职责（角色）。

- 部署（`deploy` 角色）：下载校验制品、解包、切换版本、重启服务、健康检查、失败自动回滚。
- 运维（`ops` 角色）：接收运维任务，支持自然语言由 LLM 决策工具，或显式指定工具+参数；经过安全管线（参数校验、路径白名单、Dry-run、高危审批）后执行，全过程审计落本地 SQLite。
- 全部任务由面板 Ed25519 签名，Agent 验签不过不执行。

- 使用说明：[docs/deploy-agent.md](docs/deploy-agent.md)
- 任务与协议规范：[docs/task-spec.md](docs/task-spec.md)
- 执行结果与过程数据返回规范：[docs/task-result-spec.md](docs/task-result-spec.md)

## 快速开始

需要 Go 1.22+ 和 JDK 11+（demo 会启动模拟 jar）。

```bash
go run ./cmd/deploy-agent demo
```

demo 在同一进程启动 mock 面板和一个 `deploy,ops` 角色的 Agent：

- 部署 `mock-app` 1.0.0（首次部署成功）、1.0.1（升级成功）、1.0.2（健康检查失败并自动回滚）。
- 执行一个 `ops` 工具任务 `disk_usage_check`（无需 LLM）。

任务结果通过 mock 面板接口查看：

```bash
curl http://127.0.0.1:18090/api/panel/v1/deployments
curl http://127.0.0.1:18090/api/panel/v1/deployments/job-0003
curl http://127.0.0.1:18090/api/panel/v1/nodes
curl http://127.0.0.1:18090/api/panel/v1/approvals
```

把任意 jar 打成制品：

```bash
go run ./cmd/deploy-agent pack --jar target/app.jar --app demo --version 1.0.0 --env APP_PORT=8080
```

### 调试模式（不连面板，直接跑本地任务目录）

```bash
# 执行任务目录里的 job.json，写出 agent.log / task.log / result.json
go run ./cmd/deploy-agent debug --config examples/debug/agent-debug.yaml --dir examples/debug/java
```

- 跳过签名、过期时间与角色限制，但仍严格校验任务协议；不连接面板、不读写生产本地库；
- 支持 Java / Node.js / Docker / Go 四类完整示例，详见 [examples/debug/README.md](examples/debug/README.md)；
- 部署 recipe 的 process 策略支持 `host.runtime`: 空或 `java`、`node`、`go`（配合 `host.entry`）。

## 角色与安装

通过配置 `agent.roles` 指定职责（默认 `[deploy]`）：

```yaml
agent:
  roles: [deploy, ops]   # deploy=部署, ops=运维；可只装其中一个
```

或者环境变量：`GEELATO_AGENT_ROLES=deploy,ops`。

安装脚本支持按角色安装：

```bash
# Linux（systemd）
sudo ./deploy/systemd/install.sh --roles deploy,ops \
  --panel-url http://panel.example:8081 --enroll-token <token> \
  --whitelist-paths /opt/geelato/apps,/var/log

# Windows（管理员 PowerShell）
.\deploy\windows\install.ps1 -Roles "deploy,ops" -PanelUrl "http://panel.example:8081" `
  -EnrollToken "<token>" -BinaryPath .\deploy-agent.exe -WhitelistPaths "C:\GeelatoAgent\apps,C:\logs"
```

- 角色会随注册与心跳上报给面板，面板按角色派发任务；Agent 也拒绝执行角色之外的任务类型。
- 改角色只需改配置重启，不需要重新注册。
- 只启用 `ops` 时不会触碰部署目录；只启用 `deploy` 时不加载 LLM 和运维工具。

## 运维任务与安全

- 任务模式：
  - `llm`：`{ "mode": "llm", "description": "查看磁盘占用" }`，LLM 决策工具与参数（云端 / 本地 Ollama 路由，凭证只放 Agent 本机）。
  - `tool`：`{ "mode": "tool", "tool": "disk_usage_check", "params": {...} }`，显式指定工具，仍走完整安全校验。
- 内置工具：`disk_usage_check`、`clean_logs`、`backup_database`、`service_restart`。
- 安全策略：路径白名单（启用 ops 时必填且要求绝对路径）、参数黑名单、按工具风险等级触发 Dry-run 与人工审批、服务重启白名单（`allowed_services`）。
- 高危操作通过面板 REST 审批接口等待人工同意/拒绝，等待期间任务租约持续续期。
- 所有 LLM 决策、Dry-run、审批、工具执行写入 `paths.data_dir/audit.db`。
- 每次任务执行在 `paths.data_dir/jobs/<随机目录>/` 下归档 `job.json`（任务协议）、`agent.log`（Agent 自身任务日志）、`task.log`（部署/运维执行日志）和 `result.json`（执行结果）。
- 日志支持 logging.level: debug 输出详细调试信息，并可通过 logging.file 写入本地 JSON 日志文件（按 max_size_mb / max_backups 轮转）。

## 开发与验证

```bash
make deploy-agent          # 构建当前平台
make deploy-agent-linux    # 交叉编译 Linux amd64 + arm64
make deploy-agent-windows  # 交叉编译 Windows amd64
make test-deploy           # 单元测试（含部署/运维/审批流程）
make vet-deploy            # 静态检查
```

## CI/CD 流水线

仓库内置两条 GitHub Actions 流水线：

- `.github/workflows/ci.yml`
  - 触发：任意分支 `push`、`pull_request`、手动 `workflow_dispatch`；
  - 执行 `go vet` 与 `go test ./... -count=1 -short`；
  - 交叉编译 Linux amd64 / arm64 与 Windows amd64，并在每次运行中上传 Actions artifact：
    - `deploy-agent-linux-amd64`
    - `deploy-agent-linux-arm64`
    - `deploy-agent-windows-amd64`
- `.github/workflows/release.yml`
  - 触发：推送 `v*` 标签（如 `v1.2.3`）或手动 `workflow_dispatch`；
  - 同样先测试、再编译三个平台目标；
  - 标签触发时创建/更新 GitHub Release，上传二进制与 `SHA256SUMS.txt`，并自动生成 Release Notes；
  - 标签 `v1.2.3` 会把二进制内版本号写为 `1.2.3`；分支构建版本号为 `dev-<commit>`。

发布新版本：

```bash
git tag v1.2.3
git push origin v1.2.3
```

> 注意：面板节点安装命令默认仍从仓库 `main` 分支的 `dist/deploy-agent-linux-amd64` / `dist/deploy-agent-linux-arm64` 下载；
> 如需固定版本发布，可从 GitHub Release 下载对应二进制，并在生成安装命令时配置 `PANEL_AGENT_GIT_REF` 指向对应 tag（tag 中需包含更新后的 `dist/` 文件）。

## 目录结构

```
deploy-agent/
├── .github/workflows/       # GitHub Actions：CI（push/PR 构建产物）与 Release（v* 标签发布）
├── cmd/deploy-agent/       # 入口：demo / serve / debug / jobs / pack
├── internal/
│   ├── deploy/             # 部署与运维 Agent 实现
│   │   ├── api/            # 面板协议（任务信封、deploy/ops payload、审批）
│   │   ├── artifact/       # 制品打包与解包校验
│   │   ├── audit/          # 本地审计库（SQLite）
│   │   ├── config/         # 配置加载（角色、ops、LLM、安全策略）
│   │   ├── debugrun/       # 调试模式：执行任务目录、跳过签名/角色、写 result.json
│   │   ├── executor/       # 部署执行器（java / node / go process、systemd、docker）
│   │   ├── jobstore/       # 任务归档目录（job.json/agent.log/task.log/result.json）
│   │   ├── metrics/        # 系统指标采集
│   │   ├── mockpanel/      # 内置 mock 面板（demo/测试）
│   │   ├── ops/            # 运维角色：安全管线、工具、LLM、审批
│   │   ├── panelclient/    # 面板 HTTP 客户端
│   │   ├── poller/         # 注册、心跳、按角色领任务、租约、并发调度
│   │   ├── signer/         # Ed25519 验签
│   │   ├── store/          # 本地任务库
│   │   └── testdata/       # demo 模拟应用
│   └── version/            # 编译期版本信息
├── pkg/
│   ├── audit/              # 审计记录共享结构
│   └── platform/           # 跨平台信息
├── configs/                # 配置示例
├── deploy/                 # systemd / Windows 安装脚本
├── docs/                   # 使用说明
├── examples/debug/         # 调试模式示例任务（java / nodejs / docker / go）
└── Makefile
```

## License

Proprietary - Geelato
