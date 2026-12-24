// Package tools 实现 Edge Agent 自带的运维工具集。
//
// 每个工具实现 mcp.Tool 接口，由 registry.RegisterAll 统一注册到 Host。
// 新增工具的步骤：
//  1. 新建 xxx.go，实现 mcp.Tool 接口
//  2. 在 registry.go 的 RegisterAll 里 host.Register(NewXxxTool(...))
package tools

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/ops/mcp"
	"github.com/geelato/deploy-agent/internal/deploy/ops/safety"
)

// ============================================================
// CleanLogsTool 清理日志（中危）
// ============================================================

// CleanLogsTool 删除指定目录下超过 N 天的日志文件
type CleanLogsTool struct {
	cfg safety.Config
}

// NewCleanLogsTool 构造
func NewCleanLogsTool(cfg safety.Config) *CleanLogsTool {
	return &CleanLogsTool{cfg: cfg}
}

func (t *CleanLogsTool) Name() string             { return "clean_logs" }
func (t *CleanLogsTool) RiskLevel() mcp.RiskLevel { return mcp.RiskMedium }
func (t *CleanLogsTool) Description() string {
	return "清理指定目录下超过 N 天未修改的日志文件。" +
		"路径必须在安全白名单内。建议先用 dry_run=true 预览。"
}

func (t *CleanLogsTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "日志目录的绝对路径，必须命中白名单前缀",
			},
			"pattern": map[string]any{
				"type":        "string",
				"description": "文件 glob 模式",
				"default":     "*.log*",
			},
			"older_than_days": map[string]any{
				"type":        "integer",
				"description": "清理多少天前的文件",
				"minimum":     1,
			},
			"dry_run": map[string]any{
				"type":        "boolean",
				"description": "true=只预览不删除",
				"default":     true,
			},
		},
		"required": []string{"path", "older_than_days"},
	}
}

func (t *CleanLogsTool) Execute(ctx context.Context, p map[string]any) (*mcp.ToolResult, error) {
	h := mcp.ParamHelper(p)
	path, err := h.String("path")
	if err != nil {
		return nil, err
	}
	pattern := h.StringDefault("pattern", "*.log*")
	days := h.IntDefault("older_than_days", 7)
	dryRun := h.BoolDefault("dry_run", true)

	if days < 1 {
		return nil, fmt.Errorf("%w: older_than_days must >= 1", mcp.ErrInvalidParams)
	}

	// ⭐ 安全：路径白名单校验
	if !t.cfg.IsPathAllowed(path) {
		return nil, fmt.Errorf("%w: path %q not in whitelist", mcp.ErrInvalidParams, path)
	}

	cutoff := time.Now().AddDate(0, 0, -days)
	var matched, deleted []string
	var totalSize int64

	// 真实遍历 + 可选删除（为简洁省略错误聚合；真实代码用 filepath.WalkDir）
	err = walkMatchDelete(path, pattern, cutoff, dryRun, &matched, &deleted, &totalSize)
	if err != nil {
		return nil, err
	}

	verb := "would delete"
	if !dryRun {
		verb = "deleted"
	}
	return &mcp.ToolResult{
		Success: true,
		Summary: fmt.Sprintf("%s %d files (%.2f MB), %d matched",
			verb, len(deleted), float64(totalSize)/1024/1024, len(matched)),
		Data: map[string]any{
			"matched_files": truncateList(matched, 100),
			"deleted_files": truncateList(deleted, 100),
			"dry_run":       dryRun,
			"total_bytes":   totalSize,
		},
	}, nil
}

// walkMatchDelete 遍历 + 匹配 + 删除
// 这个函数由 platform 包提供跨平台实现（避免在 tools 里直接调 os）
func walkMatchDelete(root, pattern string, cutoff time.Time, dryRun bool, matched, deleted *[]string, totalSize *int64) error {
	// 这里简化实现：用 filepath.WalkDir
	return filepathWalkDelete(root, pattern, cutoff, dryRun, matched, deleted, totalSize)
}

func truncateList(s []string, max int) []string {
	if len(s) <= max {
		return s
	}
	return append(s[:max], fmt.Sprintf("... and %d more", len(s)-max))
}

// 用到的辅助（避免 import 冲突）
var _ = strings.Contains
var _ = filepath.Join
