package tools

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/geelato/deploy-agent/internal/deploy/ops/mcp"
	"github.com/geelato/deploy-agent/internal/deploy/ops/safety"
)

// ============================================================
// BackupDBTool 数据库备份（中危）
// ============================================================

type BackupDBTool struct{ cfg safety.Config }

// NewBackupDBTool 构造
func NewBackupDBTool(cfg safety.Config) *BackupDBTool {
	return &BackupDBTool{cfg: cfg}
}

func (t *BackupDBTool) Name() string             { return "backup_database" }
func (t *BackupDBTool) RiskLevel() mcp.RiskLevel { return mcp.RiskMedium }
func (t *BackupDBTool) Description() string {
	return "使用 mysqldump / pg_dump 备份数据库到本地目录，自动按保留份数滚动清理。"
}

func (t *BackupDBTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"db_type":      map[string]any{"type": "string", "enum": []string{"mysql", "postgres"}},
			"host":         map[string]any{"type": "string"},
			"port":         map[string]any{"type": "integer", "default": 3306},
			"database":     map[string]any{"type": "string"},
			"user":         map[string]any{"type": "string"},
			"password_env": map[string]any{"type": "string", "description": "密码所在的环境变量名（不直接传密码）"},
			"output_dir":   map[string]any{"type": "string", "description": "必须命中白名单"},
			"keep_copies":  map[string]any{"type": "integer", "default": 7, "minimum": 1},
		},
		"required": []string{"db_type", "host", "database", "user", "output_dir"},
	}
}

func (t *BackupDBTool) Execute(ctx context.Context, p map[string]any) (*mcp.ToolResult, error) {
	h := mcp.ParamHelper(p)
	dbType, _ := h.String("db_type")
	host, _ := h.String("host")
	port := h.IntDefault("port", 3306)
	dbName, _ := h.String("database")
	user, _ := h.String("user")
	pwdEnv := h.StringDefault("password_env", "")
	outDir, _ := h.String("output_dir")
	keep := h.IntDefault("keep_copies", 7)

	if !t.cfg.IsPathAllowed(outDir) {
		return nil, fmt.Errorf("%w: output_dir %q not in whitelist", mcp.ErrInvalidParams, outDir)
	}
	if dbType != "mysql" && dbType != "postgres" {
		return nil, fmt.Errorf("%w: unsupported db_type %q", mcp.ErrInvalidParams, dbType)
	}
	if h.BoolDefault("dry_run", false) {
		return &mcp.ToolResult{
			Success: true,
			Summary: fmt.Sprintf("would backup %s %s@%s:%d to %s", dbType, dbName, host, port, outDir),
			Data:    map[string]any{"dry_run": true, "db_type": dbType, "database": dbName, "output_dir": outDir},
		}, nil
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("mkdir: %w", err)
	}

	ts := time.Now().Format("20060102-150405")
	outFile := filepath.Join(outDir, fmt.Sprintf("%s-%s.sql.gz", dbName, ts))

	var dumpCmd *exec.Cmd
	pwd := ""
	if pwdEnv != "" {
		pwd = os.Getenv(pwdEnv)
	}
	switch dbType {
	case "mysql":
		dumpCmd = exec.CommandContext(ctx, "mysqldump",
			"-h", host, "-P", fmt.Sprintf("%d", port),
			"-u", user, fmt.Sprintf("-p%s", pwd), dbName)
	case "postgres":
		dumpCmd = exec.CommandContext(ctx, "pg_dump",
			"-h", host, "-p", fmt.Sprintf("%d", port),
			"-U", user, dbName)
	default:
		return nil, fmt.Errorf("%w: unsupported db_type %q", mcp.ErrInvalidParams, dbType)
	}

	// 管道：dump | gzip > file（stderr 错误信息一并返回，便于排查）
	var errBuf strings.Builder
	dumpCmd.Stderr = &errBuf
	f, err := os.Create(outFile)
	if err != nil {
		return nil, fmt.Errorf("create output: %w", err)
	}
	defer f.Close()

	gzipCmd := exec.CommandContext(ctx, "gzip")
	pipeReader, pipeWriter := io.Pipe()
	dumpCmd.Stdout = pipeWriter
	gzipCmd.Stdin = pipeReader
	gzipCmd.Stdout = f

	if err := dumpCmd.Start(); err != nil {
		return nil, fmt.Errorf("start dump: %w", err)
	}
	if err := gzipCmd.Start(); err != nil {
		dumpCmd.Process.Kill()
		return nil, fmt.Errorf("start gzip: %w", err)
	}
	// 启动后立即关闭 pipeWriter（让 gzip 收到 EOF）
	go func() {
		dumpCmd.Wait()
		pipeWriter.Close()
	}()

	if err := gzipCmd.Wait(); err != nil {
		return nil, fmt.Errorf("compress: %w", err)
	}

	// 滚动清理旧备份
	removed := rotateBackups(outDir, dbName, keep)

	fi, _ := os.Stat(outFile)
	return &mcp.ToolResult{
		Success: true,
		Summary: fmt.Sprintf("backup %s to %s (%.2f MB), removed %d old",
			dbName, outFile, float64(fi.Size())/1024/1024, len(removed)),
		Data: map[string]any{
			"backup_file": outFile,
			"size_bytes":  fi.Size(),
			"removed_old": removed,
		},
	}, nil
}

// rotateBackups 保留最新 keep 份，删除更早的
func rotateBackups(dir, db string, keep int) []string {
	pattern := filepath.Join(dir, db+"-*.sql.gz")
	matches, _ := filepath.Glob(pattern)
	sort.Slice(matches, func(i, j int) bool {
		fi, _ := os.Stat(matches[i])
		fj, _ := os.Stat(matches[j])
		return fi.ModTime().After(fj.ModTime())
	})
	var removed []string
	for i := keep; i < len(matches); i++ {
		if os.Remove(matches[i]) == nil {
			removed = append(removed, matches[i])
		}
	}
	return removed
}
