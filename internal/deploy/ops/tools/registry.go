package tools

import (
	"github.com/geelato/deploy-agent/internal/deploy/ops/mcp"
	"github.com/geelato/deploy-agent/internal/deploy/ops/safety"
)

// RegisterAll 注册所有内置工具到 Host。
// 新增工具时在此处加一行即可。
func RegisterAll(host *mcp.Host, cfg safety.Config) {
	host.Register(NewCleanLogsTool(cfg))
	host.Register(NewDiskUsageTool(cfg))
	host.Register(NewBackupDBTool(cfg))
	host.Register(NewServiceRestartTool(cfg))
}
