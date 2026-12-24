package tools

import (
	"context"
	"fmt"
	"os/exec"
	"runtime"

	"github.com/geelato/deploy-agent/internal/deploy/ops/mcp"
	"github.com/geelato/deploy-agent/internal/deploy/ops/safety"
)

// ============================================================
// ServiceRestartTool 服务重启（高危，强制审批）
// ============================================================

type ServiceRestartTool struct{ cfg safety.Config }

// NewServiceRestartTool 构造
func NewServiceRestartTool(cfg safety.Config) *ServiceRestartTool {
	return &ServiceRestartTool{cfg: cfg}
}

func (t *ServiceRestartTool) Name() string             { return "service_restart" }
func (t *ServiceRestartTool) RiskLevel() mcp.RiskLevel { return mcp.RiskHigh } // ⭐ 触发审批
func (t *ServiceRestartTool) Description() string {
	return "重启系统服务（Linux: systemctl / Windows: sc.exe）。" +
		"高危操作，必须经人工审批后才会执行。"
}

func (t *ServiceRestartTool) InputSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"service_name": map[string]any{"type": "string", "description": "服务名"},
			"action":       map[string]any{"type": "string", "enum": []string{"restart", "stop", "start"}},
		},
		"required": []string{"service_name", "action"},
	}
}

func (t *ServiceRestartTool) Execute(ctx context.Context, p map[string]any) (*mcp.ToolResult, error) {
	h := mcp.ParamHelper(p)
	svc, err := h.String("service_name")
	if err != nil {
		return nil, err
	}
	action, err := h.String("action")
	if err != nil {
		return nil, err
	}
	if action != "restart" && action != "stop" && action != "start" {
		return nil, fmt.Errorf("%w: action must be restart|stop|start", mcp.ErrInvalidParams)
	}
	if !t.cfg.IsServiceAllowed(svc) {
		return nil, fmt.Errorf("%w: service %q not in allowed_services", mcp.ErrInvalidParams, svc)
	}
	if h.BoolDefault("dry_run", false) {
		return &mcp.ToolResult{
			Success: true,
			Summary: fmt.Sprintf("would %s service %s", action, svc),
			Data:    map[string]any{"service": svc, "action": action, "dry_run": true},
		}, nil
	}

	// 跨平台命令构造
	var cmd *exec.Cmd
	if runtime.GOOS == "windows" {
		cmd = exec.CommandContext(ctx, "sc.exe", action, svc)
	} else {
		cmd = exec.CommandContext(ctx, "systemctl", action, svc)
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		return nil, fmt.Errorf("%s %s: %w (%s)", action, svc, err, string(out))
	}
	return &mcp.ToolResult{
		Success: true,
		Summary: fmt.Sprintf("service %s %s ok", svc, action),
		Data:    map[string]any{"output": string(out)},
	}, nil
}
