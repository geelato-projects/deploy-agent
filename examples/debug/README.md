# Agent 调试模式示例任务

本目录提供 4 个可直接执行的完整任务：Java、Node.js、Docker、Go 部署。
每个子目录都是一个任务目录：包含符合任务协议的 `job.json` 和对应的 `artifact.tar.gz`。

## 1. 示例一览

| 目录 | 任务 ID / 应用 | 运行方式（recipe） | 端口 | 前置依赖 |
|---|---|---|---|---|
| `java/` | `debug-java-0001` / `java-demo 1.0.0` | `executor=host, strategy=process, jar=app.jar` | 18101 | `java`（JDK/JRE 11+） |
| `nodejs/` | `debug-node-0001` / `node-demo 1.0.0` | `executor=host, strategy=process, runtime=node, entry=server.js` | 18102 | `node` |
| `docker/` | `debug-docker-0001` / `docker-demo 1.0.0` | `executor=docker, compose_file=compose.yaml` | 18103 | 可用的 Docker daemon + Compose v2 |
| `go/` | `debug-go-0001` / `go-demo 1.0.0` | `executor=host, strategy=process, runtime=go, entry=app` | 18104 | Linux 可执行文件，无额外运行时；在 WSL/Linux 运行 |

四个任务的健康检查均为 `http://127.0.0.1:<端口>/actuator/health`（Docker 示例为 `/`），
返回 `{"status":"UP",...}`。

## 2. 运行方式

在 `deploy-agent` 仓库根目录执行（Windows PowerShell / WSL / Linux 均可）：

```bash
go run ./cmd/deploy-agent debug \
  --config examples/debug/agent-debug.yaml \
  --dir examples/debug/nodejs
```

替换 `--dir` 即可运行其它示例：

```bash
go run ./cmd/deploy-agent debug --config examples/debug/agent-debug.yaml --dir examples/debug/java
go run ./cmd/deploy-agent debug --config examples/debug/agent-debug.yaml --dir examples/debug/docker
go run ./cmd/deploy-agent debug --config examples/debug/agent-debug.yaml --dir examples/debug/go
```

> `examples/debug/go/artifact.tar.gz` 中是 **linux/amd64** 可执行文件：
> - 在 WSL/Linux 中用 Linux 版 `deploy-agent` 运行（见 `dist/deploy-agent-linux-amd64`）；
> - 或先执行 `bash examples/debug/go/build.sh`（默认构建 linux/amd64，可用 `TARGET_OS`/`TARGET_ARCH` 覆盖），
>   在对应平台使用匹配的 Agent 运行。

调试模式的行为（与 `serve` 的区别）：

- **不连接面板**，不注册、不发心跳、不领任务、不续租、不上报结果；
- **跳过签名、过期时间与角色（deploy/ops）限制**，但 `job.json` 仍按严格协议校验（未知字段/非法取值会拒绝）；
- 不读写生产 `paths.data_dir/deploy.db`、`audit.db`、`identity.json`、`token`；
- 运维任务仍走完整安全管线（白名单、审批、Dry-run；审批在无面板调试模式下无法人工通过，低风险工具可直接执行）；
- 执行结果只写入任务目录，成功退出码 `0`，失败或协议错误退出码 `1`。

执行成功后任务目录中会生成（每次执行覆盖）：

```text
examples/debug/<example>/
├── job.json       # 输入：任务协议（保持不变）
├── artifact.tar.gz# 输入：本地制品（相对 download_url 相对于任务目录解析）
├── agent.log      # Agent 自身处理日志（领取、开始/结束、结果写入等）
├── task.log       # 部署阶段事件与执行日志
└── result.json    # 最终结果（status/summary/error/rollback/started_at/finished_at）
```

这些运行产物已加入 `.gitignore`，不会污染仓库。

本地制品解析规则（仅调试模式；正式任务的 `download_url` 必须为完整 `http(s)://` URL，见 `docs/task-spec.md`）：

1. `http://` / `https://`：直接 HTTP 下载；
2. `file://`：读取本地文件（`file:///path/to/file`）；
3. 绝对路径：直接打开；
4. 相对路径（如 `./artifact.tar.gz`）：相对于 `job.json` 所在任务目录解析，禁止 `..` 越出任务目录。

调试配置 `examples/debug/agent-debug.yaml` 使用：

- 应用目录 `.run/debug/apps`；
- 日志级别 `debug`，输出到 stdout（`logging.file: ""`）；
- 无面板注册，因此 `panel.url` 仅用于通过配置校验。

## 3. 停止 / 清理示例应用

部署成功后应用进程会继续运行（与真实部署一致）。

- **Java / Node / Go（process 策略）**：pid 在 `.run/debug/apps/<app>/shared/run/app.pid`，
  应用输出在 `.run/debug/apps/<app>/shared/logs/app.out`。
  Linux/WSL 可执行 `kill $(cat .run/debug/apps/<app>/shared/run/app.pid)`；
  Windows PowerShell 可执行 `Stop-Process -Id (Get-Content .run/debug/apps/<app>/shared/run/app.pid)`。
- **Docker 示例**：

  ```bash
  docker compose -p docker-demo -f .run/debug/apps/docker-demo/current/compose.yaml down
  ```

- 清理全部调试应用目录：删除 `.run/debug/` 即可。

## 4. 重新构建示例制品

每个示例都附带 `build.sh`（Git Bash / WSL / Linux），会重新生成 `artifact.tar.gz`
并自动更新 `job.json` 里的 `sha256` 与 `size`：

```bash
bash examples/debug/java/build.sh    # 需要 JDK 11+（javac/jar/tar/sha256sum）
bash examples/debug/nodejs/build.sh  # 无需 Node 即可打包
bash examples/debug/docker/build.sh  # 无需 Docker 即可打包
bash examples/debug/go/build.sh      # 需要 Go 1.22+，默认 linux/amd64
# 交叉编译其它架构：TARGET_ARCH=arm64 bash examples/debug/go/build.sh
```

> Go 示例的 `build.sh` 使用 `tar --mode` 显式写入 `0755` 权限，
> 避免在 Windows 文件系统 / Git Bash 下构建时丢失可执行位。

## 5. 示例任务协议说明

以 Node.js 为例，`job.json` 的核心字段：

```json
{
  "id": "debug-node-0001",
  "attempt": 1,
  "type": "deploy",
  "agent_id": "debug-local",
  "app": "node-demo",
  "version": "1.0.0",
  "artifact": {
    "id": "node-demo@1.0.0",
    "sha256": "<artifact.tar.gz 的 sha256>",
    "size": 651,
    "download_url": "./artifact.tar.gz"
  },
  "recipe": {
    "executor": "host",
    "host": {
      "strategy": "process",
      "jar": "",
      "runtime": "node",
      "entry": "server.js"
    },
    "env": {
      "NODE_ENV": "production",
      "APP_VERSION": "1.0.0"
    },
    "healthcheck": {
      "type": "http",
      "port": 18102,
      "path": "/actuator/health",
      "interval_sec": 1,
      "retries": 15
    },
    "env_files": [],
    "precheck": {"min_free_disk_mb": 64},
    "retain_releases": 3
  },
  "exp": 0,
  "signature": ""
}
```

- `artifact.sha256` / `artifact.size` 必须与实际制品一致，否则 `download` 阶段失败；
- Go / Node.js 使用 `recipe.host.runtime` + `recipe.host.entry`，此时 `host.jar` 留空；
- Java 保持旧协议兼容（不写 `runtime` 时等价 `runtime=java`，`host.jar` 默认 `app.jar`）；
- `env_files` 示例为空，避免依赖 `paths.secrets_dir` 下的密钥文件；实际使用时可指定绝对路径的 env 文件；
- `recipe.env` 可声明随任务下发的公开环境变量（如 `NODE_ENV`、`APP_VERSION`）；process 策略启动应用时注入，优先级 `run.env` < `recipe.env` < `env_files`；密钥不要写入 `recipe.env`，应放 `env_files`；
- 本示例的 Node.js 任务通过 `recipe.env` 覆盖 `APP_VERSION` / 设置 `NODE_ENV`，无需重新打包制品即可生效；
- `signature` 与 `exp` 在调试模式被忽略，但任务协议其它字段仍严格校验。
