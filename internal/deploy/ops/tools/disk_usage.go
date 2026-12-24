package tools

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"sort"

	"github.com/geelato/deploy-agent/internal/deploy/ops/mcp"
	"github.com/geelato/deploy-agent/internal/deploy/ops/safety"
)

// ============================================================
// DiskUsageTool 磁盘占用检查（低危，可直接执行）
// ============================================================

type DiskUsageTool struct{ cfg safety.Config }

// NewDiskUsageTool 构造
func NewDiskUsageTool(cfg safety.Config) *DiskUsageTool {
	return &DiskUsageTool{cfg: cfg}
}

func (t *DiskUsageTool) Name() string             { return "disk_usage_check" }
func (t *DiskUsageTool) RiskLevel() mcp.RiskLevel { return mcp.RiskLow }
func (t *DiskUsageTool) Description() string {
	return "查询指定目录的磁盘占用情况，列出 TOP N 个大文件。仅读不写，安全。"
}

func (t *DiskUsageTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"path": map[string]any{
				"type":        "string",
				"description": "要检查的目录绝对路径",
			},
			"top": map[string]any{
				"type":        "integer",
				"description": "返回前 N 个大文件",
				"default":     20,
			},
		},
		"required": []string{"path"},
	}
}

func (t *DiskUsageTool) Execute(ctx context.Context, p map[string]any) (*mcp.ToolResult, error) {
	h := mcp.ParamHelper(p)
	root, err := h.String("path")
	if err != nil {
		return nil, err
	}
	topN := h.IntDefault("top", 20)

	if !t.cfg.IsPathAllowed(root) {
		return nil, fmt.Errorf("%w: path %q not in whitelist", mcp.ErrInvalidParams, root)
	}

	var files []fileSizeEntry
	var totalSize int64
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		files = append(files, fileSizeEntry{Path: p, Size: info.Size()})
		totalSize += info.Size()
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk: %w", err)
	}

	// 按大小降序
	sort.Slice(files, func(i, j int) bool { return files[i].Size > files[j].Size })

	if topN > len(files) {
		topN = len(files)
	}
	top := files[:topN]

	out := make([]map[string]any, 0, len(top))
	for _, f := range top {
		out = append(out, map[string]any{
			"path":    f.Path,
			"size_mb": fmt.Sprintf("%.2f", float64(f.Size)/1024/1024),
		})
	}
	return &mcp.ToolResult{
		Success: true,
		Summary: fmt.Sprintf("scanned %s, %d files, total %.2f GB, top %d listed",
			root, len(files), float64(totalSize)/1024/1024/1024, len(top)),
		Data: map[string]any{
			"total_files": len(files),
			"total_mb":    totalSize / 1024 / 1024,
			"top_files":   out,
		},
	}, nil
}

type fileSizeEntry struct {
	Path string
	Size int64
}
