// Package mcp 实现 Edge Agent 的 MCP 工具注册与调度框架。
//
// 设计参考 Anthropic 的 Model Context Protocol：
//   - Tool：声明 name、description、JSON Schema、危险等级、Execute 方法
//   - Host：注册、发现（ListForLLM 给 LLM 看）、调用（带参数校验）
//
// LLM 通过 function-calling 协议选择工具 + 生成参数，
// 真正的执行由 safety.Pipeline 在通过白名单/Dry-run 后调用 Host.Execute。
package mcp

import (
	"context"
	"errors"
	"fmt"
)

// RiskLevel 工具危险等级
type RiskLevel string

const (
	RiskLow      RiskLevel = "LOW"
	RiskMedium   RiskLevel = "MEDIUM"
	RiskHigh     RiskLevel = "HIGH"
	RiskCritical RiskLevel = "CRITICAL"
)

// NeedsApproval 是否需要人工审批
func (r RiskLevel) NeedsApproval() bool {
	return r == RiskHigh || r == RiskCritical
}

// Tool 一个可被 LLM 调用的运维工具
type Tool interface {
	// Name 工具唯一标识（如 "clean_logs"）
	Name() string
	// Description 给 LLM 看的描述
	Description() string
	// InputSchema JSON Schema，LLM 用它生成参数
	InputSchema() map[string]any
	// RiskLevel 危险等级
	RiskLevel() RiskLevel
	// Execute 执行（调用前已通过安全校验）
	Execute(ctx context.Context, params map[string]any) (*ToolResult, error)
}

// ToolResult 工具执行结果
type ToolResult struct {
	Success bool
	Summary string         // 人类可读总结
	Data    map[string]any // 结构化详细输出
}

// ParamHelper 工具参数提取辅助（避免每个工具重复写类型断言）
type ParamHelper map[string]any

func (p ParamHelper) String(key string) (string, error) {
	v, ok := p[key]
	if !ok {
		return "", fmt.Errorf("missing param: %s", key)
	}
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("param %s must be string, got %T", key, v)
	}
	return s, nil
}

func (p ParamHelper) StringDefault(key, def string) string {
	if v, ok := p[key].(string); ok {
		return v
	}
	return def
}

func (p ParamHelper) Int(key string) (int, error) {
	v, ok := p[key]
	if !ok {
		return 0, fmt.Errorf("missing param: %s", key)
	}
	switch n := v.(type) {
	case int:
		return n, nil
	case int64:
		return int(n), nil
	case float64:
		return int(n), nil
	default:
		return 0, fmt.Errorf("param %s must be int, got %T", key, v)
	}
}

func (p ParamHelper) IntDefault(key string, def int) int {
	if n, err := p.Int(key); err == nil {
		return n
	}
	return def
}

func (p ParamHelper) BoolDefault(key string, def bool) bool {
	if v, ok := p[key].(bool); ok {
		return v
	}
	return def
}

var (
	// ErrToolNotFound 工具不存在
	ErrToolNotFound = errors.New("tool not found")
	// ErrInvalidParams 参数非法
	ErrInvalidParams = errors.New("invalid params")
)
